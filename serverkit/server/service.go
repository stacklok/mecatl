package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memorytools"
	"github.com/stacklok/mecatl/engine/adapter/nofs"
	"github.com/stacklok/mecatl/engine/adapter/skillfs"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/learning"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	identitybroker "github.com/stacklok/mecatl/identitybroker/contract"
	"github.com/stacklok/mecatl/serverkit/agentcredential"
	"github.com/stacklok/mecatl/serverkit/creatediag"
	"github.com/stacklok/mecatl/serverkit/mcpapi"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// WorkspaceFactory builds the session-scoped tool.Workspace for a session root.
// The server is workspace-agnostic: the composition root injects memfs (tests)
// or osfs (production) via this seam.
type WorkspaceFactory func(root string) tool.Workspace

// ModeScopedWorkspace is an optional Workspace capability for a workspace whose
// serving depends on the executing session's permission mode. The run-entry
// funnel binds the view for the session's current mode once per run; the mode
// is fixed for a run because SetMode is refused mid-turn.
type ModeScopedWorkspace interface {
	ForPermissionMode(mode session.PermissionMode) tool.Workspace
}

// Clock returns the current wall time. It defaults to time.Now when nil so the
// server can stamp session creation timestamps deterministically in tests.
type Clock func() time.Time

// AuthorizationTimer is a cancellable process-local expiry handle.
type AuthorizationTimer interface{ Stop() bool }

// AuthorizationTimerFactory creates one expiry observation for a parked authorization.
type AuthorizationTimerFactory func(time.Duration, func()) AuthorizationTimer

// IDGenerator returns a fresh, unique session id. It defaults to a random hex
// id when nil; tests may inject a deterministic generator.
type IDGenerator func() session.SessionID

// ProviderSelector names a per-session provider+model. The zero value (both empty) means "server default" — the shared engine,
// no per-session build. It is a NEUTRAL value object owned by the server adapter:
// the composition root (internal/app) resolves it against the registry/catalog;
// the adapter never imports either. Setting ModelID with an empty ProviderID is a
// client error (a bare model on an env-derived default provider is ambiguous) —
// rejected at the create boundary before the factory is consulted.
type ProviderSelector struct {
	// ProviderID is the registry id ("" => server default).
	ProviderID string
	// ModelID is the model selector ("" => provider default; a non-empty id the
	// catalog doesn't know is passed through to the provider verbatim).
	ModelID string
	// ReasoningEffort is the per-session reasoning-effort selector: a
	// NEUTRAL token ("" / "auto" => unset, the operator default applies; otherwise
	// low/medium/high/xhigh/max). It is OPAQUE to the adapter — the composition root
	// normalises + clamps it per provider and re-mints the engine's adapter when it
	// differs from the operator default. "" keeps the operator default (and the
	// shared engine on a byte-identical default path). It composes orthogonally with
	// ProviderID/ModelID; unlike ModelID it is meaningful WITHOUT a ProviderID (it
	// rides the server-default provider).
	ReasoningEffort string
}

// SessionEngineResult is what a SessionEngineFactory returns. A host factory
// sets at least Engine, Close, ProviderID, ModelID, Capabilities and
// BuiltForMode; the other fields belong to specific factories (debug,
// agent-bound, broker, client MCP) and stay zero otherwise.
//
// It carries the built
// per-session engine, the per-session resolved input Capabilities (a NEUTRAL
// port.ProviderCapabilities computed in composition as the catalog ∩ adapter
// intersection for the session's resolved provider+model — see internal/app
// modelCapability), and the Close func that tears down that session's MCP manager
// (a no-op when no specs). A struct (not a 4-tuple) keeps the two interface-typed
// members readable and leaves room for future per-session metadata without another
// signature churn. The Service echoes Capabilities back on CreateSessionResponse
// (session_capabilities) and never recomputes it — the composition is the single
// source so the wire echo and the ListModels view cannot disagree.
type SessionEngineResult struct {
	// Engine is the built per-session engine. Required (non-nil on a nil error).
	Engine *agent.Engine
	// AgentDefinitionName acknowledges the named root actually resolved by the
	// factory. This internal composition contract is not a wire field: a context
	// selection alone cannot prove that a custom factory built the bounded catalog.
	AgentDefinitionName string
	// Capabilities is the session's resolved input capability (catalog ∩ adapter),
	// computed in composition. The server echoes it verbatim; it never recomputes.
	Capabilities port.ProviderCapabilities
	// ProviderID/ModelID are the EFFECTIVE provider+model IDENTITY this session
	// resolved to (the empty-selector default, an explicit selector, or a passthrough
	// id), computed ONCE in composition from the SAME resolved locals that feed the
	// engine — the server echoes them verbatim on CreateSessionResponse.resolved_model
	// and never recomputes. Same single-source discipline as Capabilities. The context
	// WINDOW is NOT a frozen field: Service.ResolvedModel resolves it live-first at echo
	// time via Config.ResolveContextWindow (the SAME source the engine reads), so the
	// echo and the running engine agree after a live-catalog swap with no rebuild.
	ProviderID string
	ModelID    string
	// ReasoningEffort is the EFFECTIVE reasoning effort requests for this session's
	// model carry: "" when unset (provider default) or when the model doesn't accept
	// the requested level, else that level. Computed ONCE in composition by the SAME
	// per-model check the engine's adapter applies; the server echoes it verbatim on
	// CreateSessionResponse.resolved_model and never recomputes — the SAME single-
	// source discipline as ProviderID/ModelID.
	ReasoningEffort string
	// RequestedReasoningEffort is the normalised level the session asks for ("" for
	// Auto), before the per-model check. An agent-bound session persists it, so a
	// rebuild resolves the same request even when what its model accepts has
	// changed, and a model that accepts the level gets it again.
	RequestedReasoningEffort string
	// BuiltForMode is the session PermissionMode the factory RESOLVED THE MODEL FOR
	// (the mode→model re-resolution). The factory must set it to the mode it was
	// handed — the SAME single-source discipline as ProviderID/ModelID — so the
	// Service can stamp sessionEngine.builtForMode from this one value and later
	// detect a stale engine (sess.Mode != se.builtForMode) and rebuild it at the
	// next run entry, without re-resolving any model itself. A host that returns
	// another mode makes every run entry rebuild the engine. The empty value (a
	// factory that predates the mode axis) is "no mode pin": the stale check is
	// off and a mode change never rebuilds the engine, so a plan-mode model
	// switch made by the factory does not happen.
	BuiltForMode session.PermissionMode
	// DebugMCPTools is the exact direct-tool ceiling resolved by a debug factory.
	// It contains model-facing tool names only and is persisted on the session.
	DebugMCPTools []string
	// MountedClientMCP names the client-provided MCP servers that ACTUALLY
	// CONNECTED for this session — never an echo of what was requested. It is nil
	// when no specs were passed, and SHORTER than the request when some server was
	// unreachable (the host's MCP manager keeps only successful connections).
	//
	// It exists because connecting is best-effort in composition and that is the
	// right default for ONE of the two callers, not both. The ACP adapter wants a
	// usable session even when an editor's MCP server is down; a gRPC/HTTP
	// CreateSession caller cannot see composition's WARN and would otherwise be
	// handed a session ID for a session missing tools it asked for, with no way to
	// detect it. So the factory reports the mounted set and the Service enforces
	// all-or-nothing on the wire path only (see verifyClientMCPMounted).
	//
	// A factory reached through the WIRE path MUST populate it. Leaving it empty
	// while servers were requested is treated as "nothing mounted" and fails the
	// create, rather than as "no claim made" — a guarantee a factory can silently
	// opt out of by forgetting a field is not a guarantee. Only WithClientMCP
	// (the wire-only option) turns the check on, so the ACP path and every
	// selector-only factory are unaffected.
	MountedClientMCP []string
	// MountedClientMCPTools names the individual model-facing tools (e.g.
	// "mcp__sdk__get_diagnostics") exposed by the servers in MountedClientMCP —
	// the same per-tool granularity DebugMCPTools already gets for a debug
	// session. Without this, a client-registered callback tool (SDK client.tool())
	// mounts and dispatches correctly (it is already part of this session's
	// Catalog) but every call is refused by the authority evaluator: root
	// authority is minted once, per session KIND, from the static build-time
	// catalog + the operator-global MCP manager — it has no way to see a
	// per-session client-supplied tool that did not exist until THIS session was
	// created. setPerSessionLabels folds this into the minted authority's
	// CapabilitySet the same way it already does for DebugMCPTools, so a tool
	// this session's own client just mounted is authorized to actually run.
	//
	// A factory MUST derive this from the exact same tool snapshot it put in
	// the session's Catalog (internal/app's assembleCatalog does, via a
	// before/after name diff), never from a second independent read of the
	// client MCP manager: a manager's tool list can change (a
	// tools/list_changed notification) between catalog assembly and this
	// value being read, which would authorize a DIFFERENT tool than the one
	// the model was actually offered.
	MountedClientMCPTools []string
	// RuntimeRevision is the immutable direct-MCP runtime revision used to build
	// this engine. Zero keeps compatibility for compositions without live MCP
	// publication. Engines do not hold runtime pins; run admission compares this
	// tag with the operation pin and rebuilds before use.
	RuntimeRevision uint64
	// Authority is the per-session session.Authority the factory minted
	// DIRECTLY from THIS session's own resolved catalog + resource-capability
	// list (ADR 0353) — set only by a factory whose Authority must NOT be
	// derived from Config.RootAuthority's deployment-default closure (today:
	// AgentDefSessionEngine). The zero value means "the caller derives
	// Authority the ordinary way" (Config.RootAuthority / carried-authority-
	// on-fork); every other factory leaves this zero and setPerSessionLabels
	// ignores it.
	Authority session.Authority
	// Limits is the ADR-0353 tighten-only clamped run-limit ceiling this
	// agent-bound create or successor must persist. A live runtime rebuild must
	// match the session's fixed limits or be refused. Set only by
	// AgentDefSessionEngine, which knows the bound def's configured limits;
	// nil leaves the caller's limits unchanged.
	Limits *session.Limits
	// BrokerRegistrationKeys are the exact registration keys successfully mounted
	// from the candidate broker bundle. NonBrokerRegistrationKeys is the complete
	// final-catalog partition excluding that bundle. Both are Catalog.Names metadata.
	BrokerRegistrationKeys    []string
	NonBrokerRegistrationKeys []string
	// Close releases what the engine holds, such as the session's MCP manager.
	// nil means nothing to release.
	Close func() error
}

func workspaceEnrollmentRegistrationOverlap(priorBrokerKeys, authorityTools, nonBrokerRegistrationKeys []string) (string, bool) {
	for _, key := range nonBrokerRegistrationKeys {
		if slices.Contains(priorBrokerKeys, key) && slices.Contains(authorityTools, key) {
			return key, true
		}
	}
	return "", false
}

func sameWorkspaceEnrollmentToolKeys(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	keys := make(map[string]struct{}, len(left))
	for _, key := range left {
		keys[key] = struct{}{}
	}
	for _, key := range right {
		if _, ok := keys[key]; !ok {
			return false
		}
		delete(keys, key)
	}
	return len(keys) == 0
}

// ResolvedModel is the per-session EFFECTIVE model echoed on the wire: the
// provider+model id this session resolved to plus its context window. It is the
// SINGLE composition-computed value (see Config.DefaultResolvedModel and the
// per-session SessionEngineResult fields) — the server holds it and echoes it
// verbatim, mirroring the capability-intersection single-source rule; a handler
// must never read it back off the request (model_id is empty for a default
// session and ambiguous for passthrough).
type ResolvedModel struct {
	ProviderID    string
	ModelID       string
	ContextWindow int64
	// ReasoningEffort is the effective per-session reasoning-effort token,
	// "" when none is sent. Carried on the resolved-model echo so the wire (and the
	// TUI footer) can show the active effort; it is the value held on the
	// per-session engine record (sessionEngine.reasoningEffort), not recomputed.
	ReasoningEffort string
	// RequestedReasoningEffort is the normalised level the session asks for, ""
	// for Auto (sessionEngine.requestedReasoningEffort). It differs from
	// ReasoningEffort when the model doesn't accept the level.
	RequestedReasoningEffort string
	// OverrideProviderID, OverrideModelID, and OverrideReasoningEffort echo the
	// session's explicit stored selector overrides (empty when inherited from
	// server/alias/slot configuration; "auto" when effort is pinned to provider
	// default). Carried under session_model_reset so clients never have to guess
	// explicit overrides from resolved or requested effective values.
	OverrideProviderID      string
	OverrideModelID         string
	OverrideReasoningEffort string
}

// SessionEngineFactory builds a PER-SESSION agent engine over a non-default
// provider/model selector AND/OR the client-provided streaming-HTTP MCP servers
// (specs), returning a SessionEngineResult (engine + per-session capabilities +
// close func) and an error. It is the seam the ACP adapter uses to mount an
// editor's session/new mcpServers AND the seam the gRPC/HTTP CreateSession path
// uses to bind a per-session provider/model — both WITHOUT leaking those tools (or
// the registry/catalog) into the shared engine every other session uses. A session
// needing BOTH a non-default model and client MCP gets ONE engine over ONE catalog
// from a single call (sel + specs are orthogonal inputs). The factory returns an
// error wrapping ErrInvalidArgument for an unknown/unavailable provider id. The
// composition root (internal/app) supplies it via Config.SessionEngine; when nil, a
// non-default selector or non-empty specs are rejected with ErrInvalidArgument. It
// mirrors MemberEngineFactory: the Service references the type in its signatures
// but never builds managers itself.
//
// profile is the session's tool-surface profile (issue #55), flowing exactly as
// the selector does: ProfileDefault keeps today's catalog byte-identical;
// ProfileNoFS makes the factory assemble the NO-FILESYSTEM catalog (no file
// tools, no Shell, no Parallel, no SkillDraft; file-less Subagent/Team children)
// and apply the no-FS prompt posture. A no-FS session ALWAYS routes through this
// factory — the shared engine has the FS tools baked in.
//
// governanceRoot is the SESSION's trusted host project-composition root (issue #32):
// the factory pins the per-session engine's CHILD permission resolver to it, so a per-session
// engine's subagents/members/branches resolve project permission rules from
// THEIR session's pre-fork base root — never the execution environment's guest root,
// the server flag's root, or a fork root. Empty (a no-fs session) pins no
// project root (user/CLI rules only).
//
// mode is the session's PermissionMode (the mode→model re-resolution): when it
// is session.ModePlan the composition factory re-resolves
// the engine's model through the `plan` slot (within the SAME provider — the
// provider stays fixed per session), so a planning turn runs on a strong-reasoning
// model and an executing turn on the session model (the opusplan pattern).
// ModeDefault/ModeAccept keep the session-selected model (byte-identical). The
// factory echoes the mode back as SessionEngineResult.BuiltForMode so the Service
// can detect a stale engine across a mode change and rebuild via THIS same path
// (the run-entry/rehydration seam), never resolving a model itself.
type SessionEngineFactory func(ctx context.Context, sel ProviderSelector, specs []MCPServerSpec, profile SessionProfile, workspace string, mode session.PermissionMode) (SessionEngineResult, error)

// DebugSessionEngineFactory builds the dedicated engine for a debug session.
// targetFingerprint and targetOwner bind every evidence/MCP read to the exact
// authorized target incarnation; neither may be projected to the model or wire.
type DebugSessionEngineFactory func(ctx context.Context, sel ProviderSelector, profile SessionProfile, mode session.PermissionMode, target session.SessionID, targetFingerprint string, targetOwner *session.Principal, selectedServers, toolCeiling []string) (SessionEngineResult, error)

// AgentDefSessionEngineFactory builds the dedicated engine for a session bound
// to a named AgentDef (ADR 0353): the session's catalog is built EXCLUSIVELY
// from the resolved def's own tools/mcpServers (never the deployment's default
// explorer catalog), and its minted session.Authority (SessionEngineResult.Authority)
// is derived from that SAME resolved catalog — never Config.RootAuthority's
// build-time default closure. It mirrors DebugSessionEngineFactory's shape,
// replacing the debug-target inputs with the def name that selects the engine;
// no workspace parameter is needed because catalog assembly never binds a
// filesystem root itself (the session's own tool.Environment does that at run
// time, exactly like every other per-session factory). An unresolvable
// defName is a loud error wrapping ErrInvalidArgument, mirroring how an
// unknown provider_id is handled today.
//
// limits is the caller's REQUEST Limits, threaded in RAW (never
// WithDefaults-filled by the caller — see createSession, which skips its
// general WithDefaults(cfg.DefaultLimits) fold for an agent-bound create):
// only the composition-layer factory knows the bound def's own configured
// Limits/permissionMode ceiling (AC1.12/AC1.13, ADR 0353's tighten-only
// clamps), so it alone can tell "a zero field means not supplied, inherit the
// def's cap" apart from "the operator's own default already filled it in."
// The factory returns the clamped mode via SessionEngineResult.BuiltForMode
// (echoed exactly like every other factory when no def restricts it further)
// and the clamped Limits via SessionEngineResult.Limits; the caller applies
// both to what it actually persists on the session.
//
// A placement-aware extension (memory: project, issue #33, ADR 0353 Scenario
// 2 AC2.5) still needs to know THIS session's own bound governance root
// (ADR 0291) despite the factory gaining no dedicated parameter for it — the
// caller attaches it to ctx via ContextWithAgentDefSessionRoot before invoking
// the factory; AgentDefSessionRootFromContext reads it back inside the
// factory's own composition-layer closure. The root is a placement detail of
// one extension, not a catalog input, and it still lets two agent-bound
// sessions on the SAME def but DIFFERENT placements resolve distinct
// project-memory files instead of leaking one into the other.
//
// gatewayTools are the session's tools whose calls take the identity broker's
// gateway (HelperGatewayTools of its MCP broker attachment), nil when it has
// none; no other broker route reaches the factory, since those act as the
// session with its shared grant. Like any session tools they are an ordinary
// argument, never recovered from a context value. The factory keeps those of
// the servers the definition references, minus the tools it excludes (#2938).
type AgentDefSessionEngineFactory func(ctx context.Context, sel ProviderSelector, profile SessionProfile, mode session.PermissionMode, limits session.Limits, defName string, gatewayTools []tool.Tool) (SessionEngineResult, error)

// agentDefSessionRootContextKey is the unexported context key backing
// ContextWithAgentDefSessionRoot/AgentDefSessionRootFromContext.
type agentDefSessionRootContextKey struct{}

// ContextWithAgentDefSessionRoot attaches an agent-bound session's own
// resolved governance root (ADR 0291's server-owned placement, PlacementGovernanceRoot)
// to ctx before invoking AgentDefSessionEngineFactory. root is "" when the
// session has no placement to bind to (profile: "no-fs"), which
// AgentDefSessionRootFromContext's callers treat as inert, never an error.
func ContextWithAgentDefSessionRoot(ctx context.Context, root string) context.Context {
	return context.WithValue(ctx, agentDefSessionRootContextKey{}, root)
}

// AgentDefSessionRootFromContext returns the root attached by
// ContextWithAgentDefSessionRoot, or "" if none was set.
func AgentDefSessionRootFromContext(ctx context.Context) string {
	root, _ := ctx.Value(agentDefSessionRootContextKey{}).(string)
	return root
}

// AgentDefSessionSelection identifies a bounded root build through the ordinary
// owner/execution-scoped SessionContextEngine binding lifecycle.
type AgentDefSessionSelection struct {
	Name   string
	Limits session.Limits
}

type agentDefSessionSelectionKey struct{}

// AgentDefSessionSelectionFromContext reports the bounded root requested by the
// service. SessionContextEngine must dispatch it after binding the owner sources,
// rather than constructing an ordinary explorer catalog.
func AgentDefSessionSelectionFromContext(ctx context.Context) (AgentDefSessionSelection, bool) {
	selection, ok := ctx.Value(agentDefSessionSelectionKey{}).(AgentDefSessionSelection)
	return selection, ok
}

// attachesBroker reports whether a session attaches to the MCP broker. An
// agent-bound one does only for its gateway tools (#2938), which only the
// identity broker installs, checking each call against the definition's
// ceiling; without it, an agent-bound session attaches to nothing.
func (s *Service) attachesBroker(agentBound bool) bool {
	return s.cfg.MCPBroker != nil && (!agentBound || s.cfg.IdentityBroker != nil)
}

// callAgentDefSessionEngine builds an agent-bound session's engine. brokerTools
// are its MCP broker attachment's tools, nil when it has none; only their
// gateway routes reach the factory, as its session tools.
func (s *Service) callAgentDefSessionEngine(ctx context.Context, id session.SessionID, owner *session.Principal, acquire ExecutionWorkspaceAcquirer, sel ProviderSelector, profile SessionProfile, workspace string, mode session.PermissionMode, limits session.Limits, name string, brokerTools []tool.Tool, forkSource ...session.SessionID) (SessionEngineResult, error) {
	ctx = ContextWithAgentDefSessionRoot(ctx, workspace)
	gatewayTools := HelperGatewayTools(brokerTools)
	var res SessionEngineResult
	var err error
	if s.cfg.SessionContextEngine != nil {
		ctx = context.WithValue(ctx, agentDefSessionSelectionKey{}, AgentDefSessionSelection{Name: name, Limits: limits})
		res, err = s.callSessionEngine(ctx, id, owner, acquire, sel, nil, profile, workspace, mode, gatewayTools, nil, forkSource...)
	} else {
		res, err = s.cfg.AgentDefSessionEngine(ctx, sel, profile, mode, limits, name, gatewayTools)
	}
	if err != nil {
		return res, err
	}
	// Validate a fresh payload without replacing any inherited durable authority.
	probe := session.Session{State: session.StateIdle, AgentDefinitionName: name}
	if res.Engine == nil || res.AgentDefinitionName != name {
		err = fmt.Errorf("%w: factory did not acknowledge agent definition %q", ErrFailedPrecondition, name)
	} else if bindErr := probe.BindAuthority(res.Authority); bindErr != nil {
		err = fmt.Errorf("%w: invalid agent definition authority: %v", ErrFailedPrecondition, bindErr)
	}
	if err != nil {
		if res.Close != nil {
			_ = res.Close()
		}
		return SessionEngineResult{}, err
	}
	return res, nil
}

// ModelSnapshot captures model rows and provider statuses from one publication.
type ModelSnapshot struct {
	Models         []*mecatlv1.ModelInfo
	ProviderStatus []*mecatlv1.ProviderStatus
}

// ModelInventory is a pure reader of one composition-owned publication.
type ModelInventory interface {
	CurrentModelSnapshot() ModelSnapshot
}

// WorkspaceEnrollmentCollisionError is the presentation-safe collision result
// exchanged only between root-internal composition and server seams.
type WorkspaceEnrollmentCollisionError struct{ Key string }

func (e *WorkspaceEnrollmentCollisionError) Error() string {
	if e == nil || e.Key == "" {
		return "workspace enrollment registration collision; correct the broker configuration and retry"
	}
	return fmt.Sprintf("workspace tool %q conflicts with an existing registration; correct the broker configuration and retry", e.Key)
}

func (*WorkspaceEnrollmentCollisionError) Unwrap() error { return ErrFailedPrecondition }

// SessionEngineWithToolsFactory is the explicit per-session catalogue seam used
// for host-owned wrapper tools. Tools are ordinary arguments: catalogue assembly
// must not recover them from context values or a process-global fallback.
type SessionEngineWithToolsFactory func(ctx context.Context, sel ProviderSelector, specs []MCPServerSpec, profile SessionProfile, workspace string, mode session.PermissionMode, sessionTools []tool.Tool, sessionToolKeys []string) (SessionEngineResult, error)

// ExecutionWorkspaceAcquirer lazily borrows the exact server-authorized session
// workspace as a source-only capability. The caller owns the returned release.
type ExecutionWorkspaceAcquirer func(context.Context) (tool.Workspace, func() error, error)

// SessionContextEngineFactory builds a session engine with its stored source identity.
// AgentDefSessionSelectionFromContext selects a bounded agent root, when present;
// its tools argument then holds only the root's gateway tools (see
// AgentDefSessionEngineFactory). The trailing source ID is set only while constructing a same-placement successor
// carrying a live instruction snapshot; ordinary builds and rehydration receive empty.
// sessionToolKeys carries the exact frozen registration names; nil means derive
// keys from the tools, while a non-nil empty slice requests a frozen empty set.
type SessionContextEngineFactory func(context.Context, session.SessionID, *session.Principal, ExecutionWorkspaceAcquirer, ProviderSelector, []MCPServerSpec, SessionProfile, string, session.PermissionMode, []tool.Tool, []string, session.SessionID) (SessionEngineResult, error)

// MCPServerSpec is one client or operator MCP server the host mounts into an
// engine. The Service never looks inside it: it passes the specs to the engine
// factories, keeps a copy for rehydration, and reads the name to check that every
// requested server mounted. The factory built by the host knows the concrete type
// and turns an unexpected one into an error.
type MCPServerSpec interface {
	MCPServerName() string
}

// MCPProvider is what the Service calls on the connected MCP servers: the
// catalog-level resource and prompt inspection RPCs. It is deliberately narrower
// than the MCP adapter's own Provider, which also has CallTool; the Service never
// calls a tool through it. The adapter's Manager satisfies it (asserted in
// internal/app, which imports both). An unknown server name must come back as an
// error that wraps mcpapi.ErrUnknownServer; the Service maps that to a client error.
//
// ListResources and ListPrompts take a server name; the empty name means every
// connected server and returns the union of their snapshots, while a named server
// returns only its own (or an error wrapping mcpapi.ErrUnknownServer when the name
// is not connected).
type MCPProvider interface {
	ListResources(ctx context.Context, server string) ([]mcpapi.Resource, error)
	ReadResource(ctx context.Context, server, uri string) (mcpapi.ResourceContents, error)
	ListPrompts(ctx context.Context, server string) ([]mcpapi.Prompt, error)
	GetPrompt(ctx context.Context, server, name string, args map[string]string) (mcpapi.PromptResult, error)
}

// Config wires the Service's collaborators and resolved composition values.
type Config struct {
	// BuildID is the composed binary build identity exposed by GetServerInfo only.
	BuildID string
	// ServerImplementation is the stable composition family exposed by GetServerInfo.
	// NewService admits only [a-z][a-z0-9-]{0,63}; invalid values report "unknown".
	// It must not identify an instance, deployment, topology, configuration,
	// capabilities, or authentication.
	ServerImplementation string
	// ProviderEndpoint returns the configured endpoint for a provider already known
	// to the caller and composition. It must not perform discovery, session/store or
	// config reads, or other side effects; GetServerInfo sanitizes its result before
	// every response boundary. nil and unknown providers report unavailable.
	ProviderEndpoint func(providerID string) string
	// Engine is the shared agent engine that drives every run. Required.
	Engine *agent.Engine
	// DebugSessionEngine builds dedicated no-filesystem debug-session engines.
	// Nil disables creation and makes persisted debug sessions fail closed at
	// rehydration rather than falling back to Engine or SessionEngine. A result
	// without an Engine is refused with ErrInternal, as for SessionEngine.
	DebugSessionEngine DebugSessionEngineFactory
	// AgentDefSessionEngine builds the dedicated engine for a session bound to
	// a named AgentDef (ADR 0353). Nil rejects a create naming
	// agent_definition_name with ErrInvalidArgument, mirroring the
	// DebugSessionEngine-nil posture. The composition root (internal/app)
	// supplies it.
	AgentDefSessionEngine AgentDefSessionEngineFactory
	// DebugMCP reports whether the debug factory can currently borrow selected
	// direct tools from the published direct MCP runtime. It is read on every
	// capabilities request because the runtime can change after startup. Nil
	// means unavailable.
	DebugMCP func() bool
	// Store persists and looks up sessions. Required.
	Store port.SessionStore
	// SessionCleared drops process-local state tied to a source session after a
	// successful ClearSession successor publication. nil is inert.
	SessionCleared func(session.SessionID)
	// StorageManagementAuthorized gates process-wide storage health. A nil
	// authorizer disables the management capability. It must be derived from the
	// trusted request context, never request-supplied owner data.
	StorageManagementAuthorized func(context.Context) bool
	// LocalStorageMaintenanceSingleWriter is true only when composition has proved
	// the store itself is private to this process (the in-process IsLive registry
	// plus backend family locks are then sufficient). Management authorization is
	// not such a proof. Any durable or otherwise shareable store must leave this
	// false and wire a working SessionLease before destructive migration, cleanup,
	// or automatic retention is advertised or run.
	LocalStorageMaintenanceSingleWriter bool
	// SessionLiveness carries process-local engine-owned child activity. Service's
	// own runs map covers top-level runs; delegation children never enter that map,
	// so destructive maintenance must consult both. Cross-process activity remains
	// protected by SessionLease.
	SessionLiveness port.SessionLiveness
	// RetentionPolicy is the effective operator policy projected into health.
	RetentionPolicy RetentionPolicy
	// StorageMaintenanceStatus reports the shared retention/migration/cleanup lifecycle.
	StorageMaintenanceStatus func() StorageMaintenanceStatus
	// StorageMaintenanceUpdate receives sanitized lifecycle transitions. nil keeps
	// maintenance APIs functional without process-wide health observability.
	StorageMaintenanceUpdate func(StorageMaintenanceEvent)
	// OwnershipEnforced is true only when the request edge has a verifier wired.
	// Its zero value preserves the ownerless compatibility path. When enabled,
	// create retries compare the verified issuer/subject pair before exposing an
	// existing caller-selected ID, and the store must implement port.SessionCreator
	// so no generated, forked, or scheduled session can overwrite an existing
	// snapshot; NewService refuses a store that cannot create atomically
	// (ErrConfig). The host's edge must put the verified caller on every request
	// context (session.WithPrincipal): a create without one is refused with
	// ErrFailedPrecondition, because a session nobody owns would be unreachable,
	// whatever the entry point (gRPC, HTTP, ACP, in-process). Only an explicit
	// WithOwner(nil) creates an ownerless, system-owned session.
	OwnershipEnforced bool
	// Audit, when non-nil, records two things. With OwnershipEnforced on, it
	// records each check that an API request's caller owns a host session.
	// It records each session deletion whether or not OwnershipEnforced is on.
	// Checks made for the harness's own work are not recorded. Nil means
	// auditing is off; a non-nil value must be callable.
	Audit SessionAuditor
	// ClientMCPOnCreate permits CLIENT-PROVIDED MCP servers on a session-creating
	// API request (CreateSessionRequest.mcp_servers and its HTTP peer). It is a
	// deployment/composition policy (listener-scoped authority), NOT an
	// inference the server package makes from its own socket state.
	//
	// The zero value FAILS CLOSED: a Service built without an explicit grant
	// refuses the field. That direction is deliberate — accepting an arbitrary
	// outbound endpoint plus its auth headers from an API caller lends the server's
	// ambient network authority to a remote principal, so a composition root that
	// has not thought about it must not accidentally grant it. mecated derives it
	// from listener topology (clientMCPOnCreateForListeners): permitted only on a
	// UNIX-socket gRPC listener with HTTP disabled. An attacker-named endpoint
	// carrying caller-supplied credentials lends greater ambient authority than
	// ordinary loopback traffic.
	//
	// It gates the WIRE surface only. The in-process CreateSessionWithMCP /
	// LoadSessionWithMCP entries are unaffected: their caller is the ACP adapter,
	// which is a stdio peer of the operator's own editor and has no listener at
	// all, so listener-derived policy is meaningless there.
	//
	// The SAME value drives the mcp_servers_on_create advertisement (FeatureScope),
	// so a deployment cannot advertise what it will refuse.
	ClientMCPOnCreate bool
	// PlacementProvider is the deployment-owned atomic placement seam.
	// Bind authorizes creation/successor choices, Reattach resolves only an exact
	// persisted EnvironmentRef, and ListWorktrees issues source-scoped ephemeral
	// selectors. app.Build always supplies the trusted local default; alternative
	// composition may supply one provider that owns worktree or remote placements.
	// It is mandatory. Every prompt and every reload of a saved session resolves
	// the session's placement through Reattach, never through Bind.
	PlacementProvider PlacementProvider
	// PlacementScope is the trusted deployment scope supplied to every provider
	// Bind. It must be non-empty when PlacementProvider is configured.
	PlacementScope PlacementScope
	// ExecutionTemplateAllowed is an operator-owned per-principal grant. A nil
	// function denies all public template selection even if the shared provider
	// mTLS client has a broader allowlist.
	ExecutionTemplateAllowed func(*session.Principal, string, string) bool
	// ExecutionShellDisabled refuses requests for foreground-command, which
	// this deployment never registers a Shell tool for.
	ExecutionShellDisabled bool
	// ExecutionAccess is an optional host-only run-ownership seam. Local and no-FS
	// placements leave it nil and perform no lifecycle RPCs.
	ExecutionAccess ExecutionAccess
	// ReferenceIntents enables owner-safe reconciliation of provider-retained
	// publication/deletion outcomes. Nil is fully inert.
	ReferenceIntents ReferenceIntentLifecycle
	// SessionReadLedger optionally selects a durable read-before-write ledger for
	// each session independently of its placement's content backend. The returned
	// handle must be non-nil; nil fails the run closed.
	SessionReadLedger func(session.SessionID) tool.ReadLedger
	// RootAuthority mints a complete authority set for a newly composed root.
	// A nil callback preserves host-managed legacy sessions; app.Build always wires
	// this callback with its assembled catalog. Carryover forks copy their source
	// authority instead of invoking it.
	RootAuthority func(session.SessionKind) session.Authority
	// RootAuthorityForOperation mints authority from the runtime pinned in ctx for
	// direct operations that build roots after their operation boundary.
	RootAuthorityForOperation func(context.Context, session.SessionKind) session.Authority
	ReviewDetails             *ReviewDetailRegistry
	// GuardrailCoverage projects the effective checker route and rules over the
	// already-assembled, session-specific authority. Nil reports guardrails disabled.
	GuardrailCoverage func(*session.Session) GuardrailCoverage
	// DefaultMode is applied when a CreateSession request leaves mode
	// unspecified. Defaults to session.ModeDefault when empty.
	DefaultMode session.PermissionMode
	// MaxAllowedMode is the server ceiling: the most-permissive mode sessions may
	// enter. SetMode rejects a requested mode above this ceiling with ErrInvalidArgument.
	// Empty means no ceiling (all modes reachable). Populated by the composition layer
	// from Config.MaxAllowedMode via the permission-mode token.
	MaxAllowedMode session.PermissionMode
	// EnforcingCheckerConfigured reports whether a guardrails checker is configured
	// in enforcing (not advisory) mode. Used by SetMode to gate entry into ModeAuto,
	// which requires an enforcing checker. Set by the composition root from the
	// resolved checker state at startup.
	EnforcingCheckerConfigured bool
	// DefaultLimits are the stop limits applied to a session created without
	// explicit limits. Because a zero Limits value DISABLES every stop condition
	// by design in package session, the composition root injects non-zero
	// defaults here so a default session is always bounded. Per-field: a request
	// that supplies any non-zero limit field is taken as explicit and used as-is.
	DefaultLimits session.Limits
	// Now supplies the creation timestamp; defaults to time.Now.
	Now Clock
	// AuthorizationTimer creates process-local expiry observations. It defaults to time.AfterFunc.
	AuthorizationTimer AuthorizationTimerFactory
	// NewID allocates session ids; defaults to a crypto-random hex generator.
	NewID IDGenerator
	// MCPProvider exposes the connected MCP servers' resources/prompts to the
	// catalog-level inspection RPCs. Optional and nil-safe: when nil, the list
	// RPCs return empty and the read/get RPCs return ErrNoMCPProvider.
	MCPProvider MCPProvider
	// ClientMCPPartition classifies client-provided MCP servers into the specs the
	// engine factories mount. ClientMCPFromWire is its only caller on the wire path.
	// The host sets it to the one classifier its ACP surface also uses, so both
	// surfaces reject the same entries (stdio, sse, malformed names) the same way.
	// Nil means the deployment has no classifier and refuses every non-empty
	// client MCP list with ErrClientMCPUnsupported; no factory is called, and the
	// deployment does not advertise mcp_servers_on_create. A classifier that
	// returns a nil spec is refused rather than trusted.
	ClientMCPPartition func([]mcpapi.ClientServer) ([]MCPServerSpec, error)
	// MCPSources is the startup inventory fallback used only when MCPStatus is nil.
	// Production direct MCP composition supplies the reconciler's cached status.
	MCPSources []MCPSourceInfo
	// MCPRefresh reconciles direct MCP sources and returns the exact immutable
	// runtime snapshot considered by this request. It is nil when direct refresh
	// is unavailable. Shared reconciliation outlives caller cancellation.
	MCPRefresh func(ctx context.Context) (MCPRefreshSnapshot, error)
	// MCPStatus returns the reconciler's cached publication/source status without
	// consulting an upstream source. It is nil when direct MCP is unavailable.
	MCPStatus func() MCPSourceStatus
	// Commands owns source-only slash-command bindings for each session, backing
	// ListCommands and the run-path expander. The resolver receives only the
	// authoritative stored owner/profile; execution placement is not a command
	// source. Optional and nil-safe: when nil (command expansion disabled, or no
	// expander enumerates), ListCommands returns an empty list.
	Commands CommandSourceResolver

	// SharedEngineRoot is the verified host project-composition root the shared
	// engine's policy collaborators were assembled for. Every filesystem-capable
	// placement with a different composition root must use SessionEngine, including
	// guest execution namespaces, custom environment kinds, and rootless shared deployments.
	SharedEngineRoot string

	// Agents is the resolved agent-definition snapshot taken at startup. It backs
	// ListAgents and is a pure read of this snapshot (no live discovery). The
	// composition root (internal/app) resolves the registry once and projects each
	// def into the proto form (name/description/resolved model/effective read-only
	// tool scope/permission mode/color) so the server adapter never imports the
	// agents adapter. May be empty (agent definitions disabled or none found).
	Agents []*mecatlv1.AgentInfo

	// Models seeds the resolved selectable-model inventory projected by composition.
	// It carries public ModelInfo metadata only and remains the compatibility path
	// when ModelInventory is nil.
	Models []*mecatlv1.ModelInfo
	// ModelInventory is the read-only composition-owned models/status publication
	// shared by wire responses, model-facing discovery and schedule validation.
	// When supplied, compatibility setters do not write another local snapshot.
	ModelInventory ModelInventory

	// DefaultCapabilities is the NEUTRAL per-(default provider+default model) input
	// capability — the catalog ∩ adapter INTERSECTION computed once in composition
	// (internal/app modelCapability for the registry default + cfg.Model). It is the
	// single source for BOTH the shared/default-engine session_capabilities echo
	// (when a session uses no per-session engine) AND ProviderCapabilities() (the ACP
	// gate). The server adapter holds only this neutral value — it never imports the
	// catalog or registry. The zero value (text-only) is the safe default for a
	// child/member service with no provider.
	DefaultCapabilities port.ProviderCapabilities
	// ResolveCapabilities returns the composition-owned capability intersection for
	// an exact persisted provider/model pair. It lets GetSession remain accurate
	// after process restart before the per-session engine is rebuilt. Nil preserves
	// the default-only behavior for lightweight consumers and tests.
	ResolveCapabilities func(providerID, modelID string, mode session.PermissionMode) port.ProviderCapabilities
	// ResolveSessionModel returns the composition-resolved identity for persisted
	// selector labels. GetSession uses it after restart before run entry rebuilds the
	// per-session engine. It must be side-effect free; nil preserves the default-only
	// behavior for lightweight consumers and tests.
	ResolveSessionModel func(ProviderSelector, session.PermissionMode) ResolvedModel
	// AppliedReasoningEffort returns the effort requests for a provider's model
	// carry when requested ("" for Auto) is asked for: "" when the model doesn't
	// accept it. An agent-bound session persists its requested level, so GetSession
	// uses it to echo what that session's model gets before its engine is rebuilt.
	// It must be side-effect free; nil echoes the persisted level as applied,
	// reporting no step-down.
	AppliedReasoningEffort func(providerID, modelID, requested string) string

	// Posture is the SERVER-WIDE operator posture-ladder tier as a string
	// ("strict"/"trusted"/"auto"/"yolo"), projected into the ServerCapabilities echo.
	// It tracks the server ceiling (strict and trusted share the accept-edits
	// ceiling), so a client uses it to bound which modes it may cycle to. It does
	// not grant allow-all: that follows each session's permission MODE. It never
	// changes per session.
	// Empty (the zero value / an unconfigured child service) yields no badge. String
	// passthrough — no enum on the wire (the EvNoProgress/StopBudget discipline).
	Posture string
	// ProjectTrusted is the effective project-trust decision for the launch
	// workspace, projected into the ServerCapabilities echo as CHROME ONLY. nil
	// (an unconfigured child service) leaves the echo unset.
	ProjectTrusted *bool
	// SubagentAskReviewer is the headless subagent ask reviewer state ("on",
	// "off", "inert"), projected into the ServerCapabilities echo. nil (an
	// unconfigured child service) leaves the echo unset.
	SubagentAskReviewer *string
	// DeploymentID is an optional, opaque, operator-set label for this deployment,
	// surfaced on GetServerInfo. It is empty by default and is NEVER derived from
	// hostname, pod name, or environment: infrastructure topology is not something
	// an authenticated caller is owed, and a label the operator did not choose is a
	// leak with no consenting author. Bounded and validated at the composition
	// root (mecated --deployment-id), not here.
	DeploymentID string

	// DefaultResolvedModel is the EFFECTIVE provider+model the DEFAULT/shared engine
	// resolved to (the registry default provider + cfg.Model + the default context
	// window), computed once in composition. It is the single source for the
	// resolved_model echo of a session that uses no per-session engine, the SAME
	// composition-computed single-source discipline as DefaultCapabilities — the
	// server holds only this value and never recomputes the resolution in a handler.
	// The zero value (empty ids) is the safe default for a child/member service with
	// no provider; a client maps it to a no-model-segment header.
	//
	// SetModel on a session that runs on the server default needs ProviderID
	// here: it names the provider the new model belongs to. With it empty,
	// SetModel naming a model returns ErrInvalidArgument ("the session's provider
	// cannot be determined, so model_id is ambiguous").
	DefaultResolvedModel ResolvedModel

	// DefaultModelPending is true when the DEFAULT/shared engine booted with an
	// UNRESOLVED default model (issue #262 review finding 1: the sole
	// intent-driven — ToolHive gateway — provider probed down at Build, so
	// cfg.Model stayed ""). It routes EVERY zero-selector session through the
	// per-session engine factory (sessionNeedsPerFactory) and, for a session
	// persisted before a restart into a still-down proxy, through rehydration
	// (needsRehydration) too — so the model is resolved AT SESSION-BUILD TIME
	// (resolve-at-use, mirroring the Deps.ContextWindow precedent, but at
	// session granularity) instead of being frozen at the shared engine's
	// Build-time construction. Without this, a post-boot heal
	// (registry.healDefaultModel) updates the registry's resolved default but
	// never reaches a zero-selector session, which keeps sending an empty
	// model id to the provider (the R1.4 "no-restart" promise silently broken
	// for the flagship sole-provider case). Static for the process lifetime
	// (set once in composition from the SAME condition healDefaultModel guards
	// on: an intent-driven default provider with no resolved model at Build);
	// false everywhere else (a keyed default, or an operator-configured
	// --model/--default-model) — byte-identical to today.
	DefaultModelPending bool

	// Skills is the resolved skills-inventory snapshot taken at startup. It backs
	// ListSkills and is a pure read of this snapshot (no live discovery — skills
	// are discovered once at build time and immutable for the process lifetime).
	// The composition root (internal/app) discovers the skills once and projects
	// each into the proto form (name + description); that PROJECTION (skillSnapshot)
	// lives in internal/app, not here, so the server adapter holds only the proto
	// snapshot and never reaches into the skills adapter's discovery types. May be
	// empty (skills disabled or none found).
	Skills []*mecatlv1.SkillInfo

	// Soul is the resolved soul (persona) BUILD-TIME SNAPSHOT taken at startup. It
	// backs GetSoul and is a pure read of this snapshot — the soul is selected once
	// (USER-wins precedence, project trust gate, drift check) and is immutable for the
	// process lifetime, so no live re-read is warranted. The composition root
	// (internal/app) projects the winning soul's content + soulMeta into the proto form
	// (soulSnapshot) so the server adapter never reaches into the soul adapter or the
	// composition-layer soulMeta type. nil when no soul source is wired (--no-soul or
	// none present); a nil Soul makes capabilities().Soul false and GetSoul return an
	// empty (present=false) snapshot.
	Soul *mecatlv1.SoulInfo

	// UserModel lists the CURRENT user-model entries, backing GetUserModel. Unlike
	// Soul (a startup snapshot) it is a LIVE lister: the composition root closes over
	// the user-model store's Index so a refresh reflects entries saved since startup.
	// It is the same seam idiom as Commands. Optional and nil-safe: when nil (user
	// model disabled) capabilities().UserModel is false and GetUserModel returns empty.
	UserModel UserModelLister

	// RunContext decorates the context of every run entry (start, retry, resume,
	// authorization and plan-ask continuations) and of explicit reflection when a
	// placement binder is configured, so a host binds the values its own adapters
	// read from the context (project memory reads the session's governance root
	// this way). A run entry's hook receives a context that already carries the
	// session as the causal root; reflection's receives the caller's context. It
	// must return a context derived from its argument; nil, or a nil result,
	// leaves the context as is. It cannot replace a run entry's causal root or run
	// identity: the server sets both again after the hook. Optional.
	RunContext func(ctx context.Context, info RunContextInfo) context.Context

	// ReflectSession enables explicit completed-session reflection independently of
	// automatic learning mode. Attempts expose only content-free lifecycle
	// projections from the verified caller's private partition. Proposals and the
	// mutation callbacks expose the bounded, caller-partitioned staged-learning
	// review surface.
	ReflectSession          ExplicitReflector
	Attempts                learning.AttemptRepository
	AttemptPrincipal        func(*session.Principal) string
	Proposals               learning.ProposalRepository
	ProposalManifest        ProposalManifestLoader
	ProposalPrincipal       func(*session.Principal) string
	PromoteProposal         ProposalPromoter
	UndoProposal            ProposalUndoer
	ProjectPromotionAllowed func(project string) bool
	ProposalActionAvailable func(project string) (bool, string)

	// DreamReviewer is the transport-neutral, process-local manual consolidation
	// coordinator. DreamCapabilities is the composition-computed availability
	// snapshot for the exact Build-owned project-memory and user-model stores. Both
	// zero values keep manual dreaming unavailable.
	DreamReviewer     DreamReviewer
	DreamCapabilities DreamCapabilities

	// LearnedSkills exposes caller-partitioned, agent-owned lifecycle records. The
	// publisher atomically refreshes the shared live Skill catalog after mutations.
	LearnedSkills             learning.SkillRepository
	PublishLearnedSkills      func(context.Context, learning.SkillPartition) error
	BeginSkillPublication     func(learning.SkillPartition) func()
	LiveSkillGeneration       func(learning.SkillPartition) uint64
	SkillActionAvailable      func(learning.SkillPartition, string) (bool, string)
	LearnedSkillNameAvailable func(string) bool
	LiveSkills                func(context.Context) []*mecatlv1.SkillInfo
	// SkillSourceFor returns the read-only skill source for the caller's skill view, the
	// view LiveSkills lists. It backs ListSkillFiles and ReadSkillFile. Nil, or a nil
	// result, means skills are disabled.
	SkillSourceFor func(context.Context) tool.SkillSource

	// TitleGenerationEligible is the composition-resolved eligibility check for
	// server-owned automatic title generation. Nil and false keep the durable
	// lifecycle disabled; true persists pending at session creation. It receives
	// only the neutral fixed session selector, never registry or credential access.
	TitleGenerationEligible func(ProviderSelector) bool
	// TitleGenerator is the optional Build-owned, server-private title call. When
	// absent automatic work is unavailable; it never receives session authority.
	TitleGenerator SessionTitleGenerator
	// TitleGeneratorForSession resolves a title generator for the session's fixed
	// provider selector. It takes precedence over TitleGenerator when present.
	TitleGeneratorForSession func(ProviderSelector) SessionTitleGenerator

	// SessionEngine builds a PER-SESSION engine over a non-default provider/model
	// selector AND/OR client-provided streaming-HTTP MCP servers (the ACP
	// session/new mcpServers). It is the seam that lets a session bind its OWN
	// provider/model or mount its OWN MCP tools without leaking them (or the
	// provider registry) into the shared Engine every other session uses. A
	// session with the zero selector and no client MCP, placed at
	// SharedEngineRoot, uses the shared Engine (zero overhead).
	//
	// The factory returns a SessionEngineResult with a non-nil Engine (the server
	// refuses one without, with ErrInternal, and calls its Close) and a Close when
	// the engine holds resources to release (nil means nothing to release), and
	// fills ProviderID, ModelID and Capabilities with what that engine runs: the
	// server echoes them on the wire and never recomputes them.
	// BuiltForMode must be the mode the factory was handed; the server compares
	// it with the session's mode to find an engine left stale by a mode change,
	// and the empty value turns that check off.
	//
	// When nil, these are refused or off: a non-default selector, client MCP
	// servers and the no-filesystem profile (ErrInvalidArgument), a create whose
	// placement root differs from SharedEngineRoot, rebuilding a saved session's
	// per-session engine after a restart, and SetModel (ErrFailedPrecondition;
	// the session_model_switch feature is not advertised).
	//
	// SetModel rule: SetModel accepts any model id when Models and ModelInventory
	// list no model for the session's provider (it is passed to the factory
	// verbatim, as a create selector is), and refuses an id the provider's listed
	// models do not carry. It needs a provider it can determine: the session's
	// own ProviderID, or DefaultResolvedModel.ProviderID for a session on the
	// server default; with neither it returns ErrInvalidArgument. A missing
	// model_id (and no reasoning_effort) is ErrInvalidArgument too.
	SessionEngine SessionEngineFactory
	// SessionEngineWithTools is required when MCPBroker is wired. It receives the
	// exact wrappers owned by the local broker attachment.
	SessionEngineWithTools SessionEngineWithToolsFactory
	// SessionContextEngine derives the engine from authoritative stored source scope.
	// It is composition-only; client input never selects a source context.
	SessionContextEngine SessionContextEngineFactory
	// MCPBroker owns logical broker state; Service owns only local attachments.
	MCPBroker brokercontract.Service
	// IdentityBroker is the agent identity broker, or nil when it is not
	// enabled. With it set, every root session with an owner has a broker
	// session; see openIdentityBrokerSession.
	IdentityBroker identitybroker.Service
	// IdentityAgents holds the credentials of the agents registered with
	// IdentityBroker; the MCP broker presents them on gateway calls. NewService
	// creates one when IdentityBroker is set and it is nil. Close closes it.
	IdentityAgents *agentcredential.Holder
	// IdentityBrokerListings reports that the MCP broker lists its gateway
	// routes with IdentityBroker's tokens, as the session's main agent, so a
	// workspace enrollment that begins opens the session's broker session first.
	IdentityBrokerListings bool
	// IdentityDefinitions are the references of the definitions IdentityBroker
	// loaded. A session's main agent registers with the reference of the one
	// it runs: the global definition of its name, or the built-in main. With
	// none for it, the agent registers by name only, which the broker refuses.
	// It is required with IdentityBroker: NewService refuses an empty one.
	//
	// Shortcut: sessions know their definition by name only, so the server looks up the reference the broker loaded; removed by #2548 (sessions record their exact reference).
	IdentityDefinitions []identitybroker.DefinitionRef
	// ScheduleSetup is what setting a schedule up needs besides
	// IdentityBroker; see SetUpSchedule.
	ScheduleSetup ScheduleSetupConfig
	// MCPConnectorInspector exposes local-only inventory for the bundled broker.
	MCPConnectorInspector brokercontract.ConnectorInspector
	// WorkspaceEnrollment advertises the optional pre-prompt enrollment capability.
	// It must be true only when MCPBroker attachments implement the enrollment boundary.
	WorkspaceEnrollment bool

	// ModeNeedsEngine reports whether a given session PermissionMode resolves a model
	// that DIFFERS from the shared engine's model — i.e. whether a
	// plan slot is configured and active. It is the composition-injected predicate that
	// lets a DEFAULT-FS session (which normally rides the shared engine, zero overhead)
	// be PROMOTED to a per-session factory engine when its mode would change the model.
	// The Service never resolves a model itself; it asks this predicate.
	//
	// When nil (no plan slot configured) a default-FS session is NEVER promoted
	// (a mode flip changes nothing, the shared engine is unchanged). This is the
	// regression-guard seam: composition wires it ONLY when a plan slot is active.
	ModeNeedsEngine func(mode session.PermissionMode) bool

	// OperationPin pins one immutable direct-MCP runtime for a root run. The
	// returned context carries the generation into composition factories and child
	// engines; release is called only when the run registry settles. Nil disables
	// runtime publication integration.
	OperationPin func(context.Context) (context.Context, func(), error)
	// OperationRevision reads the revision carried by OperationPin. Shared and
	// cached engines are rebuilt before use when their tag differs.
	OperationRevision func(context.Context) (uint64, bool)
	// SharedEngineRevision tags Engine's build-time direct-MCP generation.
	SharedEngineRevision uint64

	// MemberEngine builds a team member's Engine from the shared team and the
	// member spec (see engine/agent.MemberEngine). It is the seam that wires
	// the agent-team RPCs: when nil, those RPCs return ErrTeamsDisabled. The
	// composition root supplies it (internal/app), capturing the per-member
	// catalog (read-only base + MemberTools, plus mutating tools only for a
	// Mutating member) and the provider/model.
	MemberEngine MemberEngineFactory
	// MemberEngineForOperation resolves the direct RunTeam member factory from the
	// operation-pinned context acquired at RunTeam. Nil uses MemberEngine.
	MemberEngineForOperation func(context.Context) MemberEngineFactory
	// MemberEngineWithHelperTools resolves the member factory of a team rooted
	// in a session whose identity broker gateway tools (see HelperGatewayTools)
	// its generic members get. Nil, or a nil result, uses the factories above.
	MemberEngineWithHelperTools func(ctx context.Context, helperTools []tool.Tool) MemberEngineFactory
	// TeamGoalUntrusted, when true, re-fences the gRPC/HTTP CreateTeam goal as
	// UNTRUSTED data in member and synthesis prompts (threaded to
	// agent.WithUntrustedGoal). DEFAULT false: the goal is the team's TRUSTED
	// top-level instruction (its provenance is the deployment/operator that owns the
	// gRPC front door, not a peer — peer messages and task descriptions stay fenced
	// regardless). A multi-tenant / relay deployment that interpolates untrusted
	// end-user text into the goal should set this true so the goal is fenced as data.
	// It is a composition decision (the deployment knows the goal's provenance); the
	// supervisor only takes the bool.
	TeamGoalUntrusted bool
	// TeamTokenBudget is the team-wide cumulative token budget threaded into every
	// CreateTeam supervisor (agent.WithTeamTokenBudget). 0 disables. The per-request
	// proto knob is deferred.
	TeamTokenBudget int
	// Forker isolates a Mutating team member's workspace (force-copy: own `.git`).
	// Optional; required only if a Mutating member is spawned.
	Forker tool.EnvironmentForker
	// ReadOnlyForker isolates a read-only-isolated team member's workspace as a cheap
	// git worktree (shares the base repo's `.git` ⇒ full history) so an inspect-only
	// member can run a shell (git log/show, build, test) confined to a throwaway
	// checkout. Optional; required only if the member factory marks any read-only
	// member IsolateReadOnly (which the composition root does only when this is
	// wired). When nil, read-only members base-share with no shell.
	ReadOnlyForker tool.EnvironmentForker
	// SharedBaseWorkspace re-views a team's base workspace for a BASE-SHARING
	// read-only member (the no-shell fallback tier) so it never inherits a relaxed
	// base's out-of-root reach (the path-escape-posture Scenario 5 boundary —
	// threaded to agent.WithTeamSharedBaseWorkspace). The composition root wires it
	// whenever the Workspaces factory may return a relaxed workspace (auto/yolo).
	// Optional; nil shares the base verbatim.
	SharedBaseWorkspace func(tool.Workspace) tool.Workspace
	// TeamHooks fires the team lifecycle hooks (TeammateIdle) and is passed to
	// member coordination tools for the TaskCreated / TaskCompleted gates.
	// Optional.
	TeamHooks port.HookRunner
	// MaxTeams caps the number of live (un-cleaned) teams the registry holds at
	// once, bounding the leak when clients create teams but never CleanupTeam.
	// CreateTeam returns ErrTooManyTeams (ResourceExhausted) when the cap is
	// reached; cleaning up a created/done team frees a slot. Defaults to
	// defaultMaxTeams when zero.
	MaxTeams int

	// MaxSessionEngines caps the number of live (un-released) PER-SESSION engines
	// the registry holds at once (CWE-770). A per-session engine is registered when
	// a session needs a non-default provider/model selector OR client-provided MCP
	// servers. The ACP surface drains them on editor disconnect, but the gRPC/HTTP
	// surfaces have no teardown signal, so without a cap a hostile authed client
	// could call CreateSession with a valid provider_id repeatedly (never closing)
	// and grow the map unbounded. createSession returns ErrTooManySessionEngines
	// (ResourceExhausted) when the cap is reached; CloseSession / EndSession frees a
	// slot. It is a generous count (a session is multi-turn and its engine MUST
	// persist across turns, so this is NOT terminal-state eviction). Defaults to
	// defaultMaxSessionEngines when zero.
	MaxSessionEngines int

	// SessionEngineIdleTimeout bounds how long a per-session engine may stay
	// registered, unused, for a session this process does not own: one with no
	// valid session lease held here and no local run. On a multi-replica
	// deployment that is the engine a replica built when it served CreateSession
	// for a session whose lease another replica then took; no close ever reaches
	// it. Such engines are released once idle this long (checked as engine
	// registrations arrive), and released least recently used first whenever
	// MaxSessionEngines is reached, before a create or hydration is refused. A
	// later run on this replica rebuilds the engine exactly as after a restart.
	// Applies only while a SessionLease is wired and supported. Zero selects
	// defaultSessionEngineIdleTimeout; negative disables the idle bound and keeps
	// the release under capacity pressure.
	SessionEngineIdleTimeout time.Duration

	// OnCloseSession, when non-nil, is invoked by CloseSession with the closing
	// session id BEFORE the per-session engine teardown. It is the composition
	// seam for releasing session-scoped state the Service does not own — currently
	// the per-session LEARNED permission rules (issue #3), evicted via
	// permstore.Memory.Forget so they do not outlive the session. Optional and
	// nil-safe.
	OnCloseSession func(session.SessionID)

	// OnReleaseSession, when non-nil, is invoked instead of OnCloseSession when
	// this process releases its local state for a session it does not own
	// (idle or capacity reclaim, or a close served by a non-owner). The session
	// stays live elsewhere and may rehydrate here later, so it must release only
	// process-local state that rehydration rebuilds and must not retire
	// per-session bindings that OnCloseSession retires permanently. Nil skips the
	// callback for such releases. Optional and nil-safe.
	OnReleaseSession func(session.SessionID)

	// EventLog durably records the relay-side event projection per session.
	// Relays observe every event, including the
	// drain-to-discard tail, while their run-scoped recorders coalesce streaming
	// text deltas before Append; the loop itself stays storage-agnostic (it only
	// emits). Optional and nil-safe: when nil the relay records nothing
	// (byte-identical to the pre-3a behaviour). The composition root wires the
	// durable jsonlstore Store (which also implements EventLog) or an in-memory
	// sibling when no store dir is configured.
	//
	// Deleting a session removes its events too. A log that is the Store value
	// itself (the JSONL and Redis stores) loses them in the store's own Delete;
	// a log that is a separate value loses them through the optional
	// port.EventLogDeleter, which the service calls once the store delete
	// succeeded. A failed event delete is logged and not retried. A log that
	// does not implement it keeps its records.
	EventLog port.EventLog

	// Diagnostics is the operational logging sink the relay uses to WARN once per
	// recorder after EventLog.Append failures (a best-effort durable log must not
	// break the live stream). Optional and nil-safe: when nil, Append failures are
	// silently tolerated (the durability gap is the only effect). The composition
	// root supplies the same sink the rest of the build uses.
	Diagnostics port.Diagnostics

	// SessionLoadFailureMetric records one bounded class for each non-not-found
	// GetSession load failure under ownership enforcement. It receives no target,
	// principal, locator, cause, blob, or size. Optional and nil-safe; diagnostics
	// remain enabled when this callback is nil.
	SessionLoadFailureMetric func(port.SessionLoadFailureClass)

	// ReplayApprovals repopulates the in-memory learned-rule store (permstore) for a
	// loaded session from its durable EventLog allow-always verdicts. The permstore
	// is in-memory and lost on restart, so without this a previously allow-always'd
	// tool would re-ask after a process restart. The composition root (internal/app)
	// supplies the closure — it owns BOTH the EventLog and the Policy.Learn seam, so
	// it reads the verdicts, correlates each allow-always askID back to its ToolCall
	// in the loaded conversation (the askID encodes the call id; see agent.newAskID),
	// and re-Learns the reconstructed rule. Keeping the correlation in composition
	// keeps the EventLog event METADATA-ONLY (no raw args on the wire) while the real
	// rule is rebuilt from history the session already carries (no leak).
	//
	// The Service invokes it from loadAndReopen (the single run-entry funnel) AT MOST
	// ONCE per session id per process: a freshly-created in-memory session learns
	// live, so it never needs a replay, and a re-run of an already-replayed session
	// would only re-derive idempotent rules. Optional and nil-safe: when nil (no
	// store, or replay not wired) loadAndReopen does nothing extra.
	ReplayApprovals func(ctx context.Context, sess *session.Session)

	// ResolveContextWindow is THE live-first context-window resolver injected by
	// composition (the SAME reg.windowResolver the engine reads via Deps.ContextWindow,
	// wrapped to int64: override→live→catalog→128k floor). Service.ResolvedModel
	// consults it for BOTH the default-session and the per-session-engine branch, so
	// the wire echo is byte-identical to the engine's resolve-at-use window. nil keeps
	// the baked DefaultResolvedModel.ContextWindow verbatim — the memstore/driver/test
	// paths. Only the ContextWindow scalar is resolved; provider/model identity never
	// recomputes.
	ResolveContextWindow func(providerID, modelID string) int64
	// AwaitContextWindow blocks run admission until composition can safely resolve
	// the effective provider/model window. Nil preserves compatibility for embedders.
	AwaitContextWindow func(context.Context, string, string) error

	// SessionLease is the OPTIONAL cross-process single-writer seam. When wired, the run-entry funnel acquires a per-session
	// lease (AFTER the same-process runEntryMu, so same-process exclusion stays
	// cheap) before driving the engine, refreshes it from a Service-owned renewer
	// goroutine, and releases it on CloseSession / shutdown. A competing process
	// holding the lease makes StartRunContent / resumeFromAwaiting fail with
	// ErrSessionLeasedElsewhere. Optional and nil-safe: when nil there is NO
	// acquire, NO renewer, and NO release — the single-writer-by-affinity
	// posture. The loop NEVER imports port.SessionLease;
	// the renewer and the held-lease registry live entirely on Service (the same
	// storage-agnostic discipline as EventLog). A backend that reports
	// ErrLeaseUnsupported is stickily disabled (one INFO, then the no-lease path).
	SessionLease port.SessionLease

	// MutationCapability is the process-local admission gate shared by Service
	// and the engine's guarded persistence/recorder adapters. Composition supplies
	// one instance to both: the engine's Deps.Store is GuardStore of this
	// capability. Shutdown then keeps a parked run's persisted handoff with or
	// without a lease; an engine that saves to the store directly replaces it with
	// its cancellation save. When nil, Service creates the matching local gate,
	// which only the Service's own saves use. Without a lease the gate admits every
	// mutation except a preserved handoff's.
	MutationCapability *SessionMutationCapability

	// LeaseOwner is this process's owner-identity string for SessionLease, built
	// once per Build (e.g. "<hostname>-<pid>-<nonce>") so two Builds in one
	// process get distinct owners. Ignored when SessionLease is nil.
	LeaseOwner string

	// LeaseTTL is the lease lifetime requested at Acquire and the renew window;
	// the renewer ticks at LeaseRenewInterval (default LeaseTTL/3). A non-positive
	// value defaults to defaultLeaseTTL. Ignored when SessionLease is nil.
	LeaseTTL time.Duration

	// LeaseRenewInterval is how often the renewer refreshes a held lease. A
	// non-positive value defaults to LeaseTTL/3. Ignored when SessionLease is nil.
	LeaseRenewInterval time.Duration

	// LeaseReleaseWhenIdle releases a session's lease as soon as nothing on this
	// process needs it: after a run's terminal snapshot is saved and the run has
	// left the registry, and after a control that started no run. While a run is
	// live the lease is held and renewed as before. The default, false, holds the
	// lease for as long as the session stays loaded on this process, released only
	// by CloseSession, drain and shutdown. With either value, a prompt refused
	// because the session awaits an approval gives back a lease it took itself.
	//
	// Turn it on for a service with several replicas behind a load balancer: the
	// next turn of a finished conversation can then be served by any replica
	// instead of failing with ErrSessionLeasedElsewhere on every replica but the
	// one that ran the previous turn. Only the lease is released. The per-session
	// engine stays until SessionEngineIdleTimeout reclaims it, so a later turn on
	// the same replica stays cheap. A replica that gives up the lease between
	// turns rebuilds the session from the store when it takes the next turn, the
	// way a restart does.
	//
	// The lease is kept while a run is parked for external authorization, and
	// across the two runs of a plan approval the server continues itself (exact
	// plan control, ApprovePlan and headless auto-approve), so the proceed run
	// cannot lose the session in between. ApprovePlan appends its stream to the
	// event log itself, so a caller that only relays the stream never appends
	// after the release. A plan approval that the client continues with its own
	// prompt releases like any other run: that prompt takes the lease again, and
	// fails with ErrSessionLeasedElsewhere if another replica won it first, so the
	// client retries. An authorization or workspace enrollment control that starts
	// no run gives back only a lease it took itself. A run that fails admission
	// after it took the lease still keeps it, except for the refused prompt above.
	//
	// Live fan-out (Subscribe, StreamSessionLive) is process-local, so a client
	// watching one replica does not see the events of a run on another; the
	// durable watch (the event log) is the cross-replica path. Ignored when
	// SessionLease is nil.
	LeaseReleaseWhenIdle bool

	// Scheduler is the OPTIONAL in-process scheduled-tasks tick loop (issue #189).
	// When wired, NewService stores it on the Service so Close drains it
	// (Stop cancels the tick loop + joins in-flight fires) and Drain arms its drain
	// gate (no new fires mid-tick during shutdown). The scheduler is STARTED by
	// composition (app.Build) AFTER NewService — its FireFunc closes over the
	// Service, so Build calls SetFire then Start; NewService does NOT start it.
	// nil = no scheduling (the byte-identical default). Only an untyped nil
	// means that: a typed nil pointer in the interface counts as wired.
	//
	// NOTE: this field is the LEGACY late-attach path. The schedule surface now
	// lives on the store-shaped scheduleManager — see ScheduleManager
	// below. NewService still seeds the Service's manager-side scheduler reference
	// from this field for byte-identical Close/Drain; composition attaches the
	// scheduler via SetScheduler (delegated to the manager) AFTER NewService.
	Scheduler ScheduleFirer

	// ScheduleManager is the pre-Service store-shaped schedule manager:
	// the validated create/read/update/fire seam constructed BEFORE buildEngine
	// from the store + now-func, with the scheduler / model-inventory as
	// late-bound atomic fields. When non-nil, the Service delegates its nine
	// port.ScheduleManager methods + EmitScheduleEvent + GetFire to it — the RPC
	// surface is byte-identical. When nil, the Service self-constructs one from
	// Store (the legacy test path + any caller that does not pre-construct); a
	// store that backs no ScheduleStore yields a nil manager (the honest
	// no-scheduling path). Composition (app.Build) constructs the manager from
	// the store before buildEngine and hands it here — the SAME manager its
	// shared catalog's Schedule tool factory resolves (one manager, one
	// truth). The field is the CONCRETE *scheduleManager (exposed to
	// composition as the ScheduleManagerImpl alias) so the typed-nil
	// discipline holds end-to-end: a store with no ScheduleStore yields an
	// untyped nil here, never a non-nil interface boxing a nil pointer.
	ScheduleManager *scheduleManager

	// PlanModeAutoApprove is the OPT-IN, OPERATOR-TIER-ONLY, DEFAULT-OFF flag that
	// auto-approves a plan-mode PresentPlan ask when the run ends without a human
	// operator. It is a deliberate autonomous-approval capability — an operator
	// deployment decision, NEVER load-bearing for safety. When true AND the engine
	// is headless (no interactive client attached), the Service auto-resolves a
	// parked plan-approval ask via the EXISTING ApprovePlan path (ModeDefault + a
	// loud note). It does NOT fire when interactive (a human can approve), NOT in
	// non-plan modes, NOT for non-plan asks. DEFAULT false (the existing safe
	// default: headless plan ask is auto-denied by the engine). Composition
	// (internal/app) sets this from Config.PlanModeAutoApprove; the cmd mains wire
	// the --plan-mode-auto-approve flag.
	PlanModeAutoApprove bool

	// Interactive reports whether a HUMAN approver is attached to the main engine's
	// runs (a live Converse / HTTP-SSE client that can answer a permission ask).
	// It mirrors app.Config.Interactive (threaded onto the engine's Deps.Interactive)
	// and gates the PlanModeAutoApprove observer: an interactive deployment NEVER
	// auto-approves (the human answers). DEFAULT false (fail-safe: the observer
	// treats the deployment as headless).
	Interactive bool
}

// defaultMaxTeams is the live-team registry cap applied when Config.MaxTeams is
// zero. It bounds memory growth from teams that are created but never cleaned up.
const defaultMaxTeams = 64

type liveInstructionSnapshot struct {
	incarnation session.IncarnationID
	snapshot    session.InstructionSnapshot
}

// defaultMaxSessionEngines is the per-session engine registry cap applied when
// Config.MaxSessionEngines is zero. It is generous (a per-session engine is a
// legitimate per-conversation resource) but finite, so a client that never
// releases its selector/MCP sessions cannot grow the map without bound (CWE-770).
const defaultMaxSessionEngines = 1024

// defaultSessionEngineIdleTimeout is Config.SessionEngineIdleTimeout's default.
const defaultSessionEngineIdleTimeout = 5 * time.Minute

// defaultLeaseTTL is the session-lease lifetime applied when Config.LeaseTTL is
// zero and a SessionLease is wired. The renewer ticks at LeaseTTL/3 by default,
// so a 30s TTL is refreshed every 10s — comfortably ahead of expiry even with a
// slow store, while keeping a crashed holder's lease recoverable within ~30s.
const defaultLeaseTTL = 30 * time.Second

// leaseAcquireTimeout bounds a SessionLease.Acquire / Release call. Acquire runs
// on the run-entry hot path UNDER s.runEntryMu, so a wedged k8s/driver backend
// must not stall run-entry indefinitely; Release runs on a detached ctx at
// session close. Both are single small RPCs, so a few seconds is generous.
const leaseAcquireTimeout = 5 * time.Second

// leaseRenewFraction bounds a SessionLease.Renew call to a fraction of the renew
// interval, so a wedged backend's Renew gives up well before the next tick (and
// long before the TTL) rather than blocking the renewer goroutine. The bound is
// computed from LeaseRenewInterval (renewTimeout), never a flag.
const leaseRenewFraction = 2

// recoverNoticeText is the advisory emitted as an EvRecoverNotice event when a
// permanently-failed session is recovered for re-entry (issue #346). It surfaces a
// clear, actionable message: the prior failure was permanent, so retrying the same
// request replays the same rejection. It does NOT block the run — Recover stays
// honest (retry POSSIBLE, not guaranteed). The notice is emitted at run-START and
// rendered as a transient footer status line (the run's first event overwrites it);
// it is a prompt to START A NEW SESSION, not to /clear — /clear only wipes the local
// transcript and the next prompt re-enters the SAME poisoned server session.
const recoverNoticeText = "this session's last turn failed on a permanent provider error; " +
	"retrying replays the same request and will fail again. Start a new session, or change the request."

// ErrConfig is returned by NewService when a required dependency is missing.
var ErrConfig = errors.New("server: invalid config")

// engineCloseTimeout bounds aggregate shutdown work that may call external
// adapters. It is a `var` so tests can shrink it; one deadline covers every
// concurrent detachment rather than multiplying by the attachment count.
var engineCloseTimeout = 10 * time.Second

// Service is the surface-agnostic application service shared by the gRPC and
// HTTP/SSE adapters. It owns session lifecycle (create/lookup), starts runs on
// the shared engine, and keeps a registry of in-flight runs keyed by session id
// so out-of-band approve/cancel reach the right run. It is safe for concurrent
// use.
//
// # Persistence and auto-resume
//
// The engine mutates the session in place over a run and the Service persists
// it to the SessionStore at meaningful transitions: at create, when the run
// pauses awaiting approval (see Persist), and at run end. With a durable store
// (jsonlstore via --store-dir) the latest snapshot therefore survives a process
// restart.
//
// A registered run is removed by the wire adapter that owns the stream: each
// adapter `defer`s FinishRun(id, run) after it finishes draining run.Events()
// (the channel closes when the run terminates). The Service does not deregister
// runs on its own — there is no internal relay goroutine that does so.
//
// GetSession, Approve and Cancel for a session id NOT in the in-memory run
// registry fall back to SessionStore.Load, so a session created (or last
// persisted) before a restart is still observable and its terminal/awaiting
// state is loadable. An in-flight STREAM does not survive a restart: the
// *agent.Run and its event channel live only in process memory. A persisted
// awaiting session is resumable instead: an approval that finds it only in the
// store (ResolveRunAsk → resolvePersistedRunAsk, or Approve → resumeFromAwaiting)
// rebuilds the engine and re-enters the loop at the ask via
// Engine.ResumeApproval. A Cancel that finds the session only in the store —
// with no live run — returns ErrNoActiveRun rather than silently succeeding.
type Service struct {
	cfg Config

	// placementBinder is the sole creation/successor placement binding seam.
	// It is nil only for legacy hand-built configurations that have not migrated.
	placementBinder *PlacementBinder
	// placementAttachMu serializes exact-ref attachment creation without holding
	// Service.mu across provider I/O. attachedPlacements shares one daemon handle
	// across sessions and long-lived team borrowers of the same exact ref.
	placementAttachMu  sync.Mutex
	attachedPlacements map[session.EnvironmentRef]*servicePlacementAttachment

	// openRecordRefusals remembers converted identity broker opens whose
	// record the broker's audit sink did not accept, so a repeat fails as
	// unavailable rather than as a refused token.
	openRecordRefusals openRecordRefusals

	// models is the selectable-model inventory, SEEDED from cfg.Models at
	// construction and atomically SWAPPED by SetModels when the composition layer's
	// background live-catalog refresh completes (multi-provider live listing). It is
	// an atomic.Pointer so ListModels and the ModelSelection capability read it
	// lock-free while the refresh writes it race-free (verified under -race). The
	// pointer is never nil after NewService (it is initialised to the seed, possibly
	// an empty slice). The registry/catalog/lister never reach here — only the
	// projected []*mecatlv1.ModelInfo crosses this seam.
	models atomic.Pointer[[]*mecatlv1.ModelInfo]

	// providerStatus carries the LIVE-LISTING outcome per intent-driven provider
	// (issue #262: the ToolHive LLM gateway) — ok/unreachable/unauthorized/empty
	// plus a short remediation hint. SEEDED empty at construction, atomically
	// SWAPPED by SetProviderStatus (the composition-layer twin of SetModels: the
	// Build-time probe sets the initial value, and every subsequent live-model
	// refresh — background or on-demand — re-projects it). Never nil after
	// NewService.
	providerStatus atomic.Pointer[[]*mecatlv1.ProviderStatus]
	// referenceIntentWarned bounds diagnostics for retained ambiguous intents.
	referenceIntentWarned atomic.Bool

	// modelsRefresher is the OPTIONAL composition-supplied closure ListModels
	// calls before returning its snapshot (issue #262, R1.4: a proxy started
	// after boot must appear on the NEXT /models open, no restart). nil (the
	// default — no intent-driven provider registered) makes ListModels a pure
	// snapshot read, byte-identical to before this feature. The refresher owns
	// its own self-guarding (which providers are stale, cooldown); this seam
	// only decides WHETHER to call it. Set at most once, in Build, before the
	// service starts serving — the atomic.Pointer is defensive-safe, not
	// load-bearing for a race that cannot occur in practice.
	modelsRefresher atomic.Pointer[func(context.Context)]

	mu    sync.Mutex
	runs  map[session.SessionID]*runState
	teams map[string]*teamState
	// reviewDetails is live-only human display data owned by root-run lifecycle.
	reviewDetails *ReviewDetailRegistry
	// teamsReserving counts CreateTeam calls that have passed the MaxTeams check
	// but have not yet registered. Enrolment acquires member leases and publishes
	// durable member snapshots, so the cap must be claimed BEFORE that work: a
	// capacity refusal afterwards would strand both. Guarded by mu, like teams.
	teamsReserving int
	// sessionEngines holds the per-session engines — built for a session that needs
	// a non-default provider/model selector (gRPC/HTTP CreateSession) OR
	// client-provided MCP servers (ACP session/new). The ACP surface drains them on
	// editor disconnect (closeTrackedSessions) and Service.Close drains the rest on
	// shutdown, but the gRPC/HTTP surfaces have NO connection-teardown signal — a
	// client that creates selector sessions and never calls CloseSession/EndSession
	// would otherwise grow this map unbounded (CWE-770). So it is also CAPPED at
	// Config.MaxSessionEngines (mirroring MaxTeams): createSession returns
	// ErrTooManySessionEngines once the cap is reached, and CloseSession frees a slot.
	// With a session lease wired, engines of sessions this process does not own
	// are also released (session_engine_reclaim.go).
	sessionEngines map[session.SessionID]*sessionEngine
	// lastEngineReclaim is when reclaimSessionEngines last swept for idle engines
	// of sessions this process does not own. Guarded by mu.
	lastEngineReclaim time.Time
	// instructionSnapshots is process-local guidance, bounded independently of engine
	// registrations so shared-engine sessions cannot accumulate without limit.
	instructionSnapshots map[session.SessionID]liveInstructionSnapshot
	// brokerAttachments are process-local handles. Closing one never deletes the
	// broker's logical session state. brokerMu serializes attach/build/commit,
	// local detach, and permanent logical deletion for one canonical session ID;
	// it is separate from runEntryMu because engine rebuilds may already hold that
	// run-entry lock.
	brokerAttachments map[session.SessionID]brokercontract.Attachment
	brokerMu          keyedMutex
	// authorizationExpiry is Service-owned and guarded by mu.
	authorizationExpiry map[session.SessionID]*authorizationExpiry
	// leaseHolds counts, per session, the callers that need the session lease
	// while no run of theirs is registered (Config.LeaseReleaseWhenIdle). It is
	// guarded by mu. See holdLease.
	leaseHolds map[session.SessionID]*leaseHoldCount
	// beforeAuthorizationContinuationStart is an inert test synchronization seam.
	// It is configured before serving and runs while the continuation handoff lock
	// is held, immediately before cancellation is disarmed.
	beforeAuthorizationContinuationStart func()
	// beforeApprovePlanContinuationStart and beforeAutoApproveContinuationStart
	// are inert test synchronization seams. They are configured before serving
	// and run between the two runs of a plan approval, after the plan run has
	// settled and before the proceed run starts.
	beforeApprovePlanContinuationStart func()
	beforeAutoApproveContinuationStart func()
	// steerPromotionStarted and steerPromotionRegistered are inert test
	// synchronization seams. They run after a steer is admitted to promotion and
	// after its replacement run is registered, respectively.
	steerPromotionStarted    func()
	steerPromotionRegistered func()
	closed                   bool
	shutdownComplete         bool
	closeMu                  sync.Mutex
	// sessionEnvironments holds per-session Environment OVERRIDES. When an entry
	// is present for a session id, StartRun uses it as the COMPLETE execution
	// environment (Workspace + optional bound CommandRunner + accurate ref) instead
	// of building one from the shared Workspaces + runner factories. It mirrors
	// sessionEngines exactly: registered by a surface adapter (the ACP adapter,
	// to route file I/O through the editor's fs/* buffers; the no-fs profile, to
	// install the honest file-less workspace), preferred by StartRun, and evicted
	// by CloseSession (editor disconnect) / drained by Close (shutdown). It is
	// bounded by connection lifetime, not a count — same rationale as
	// sessionEngines. The gRPC/HTTP surfaces never register an override, so their
	// behavior is unchanged.
	//
	// An override is a COMPLETE shell-less (or shell-bearing) Environment the
	// creator owns: the creator supplies the accurate ref (Kind/ID) and the
	// correct CommandRunner (nil for a file-less/buffer namespace). The Service
	// does NOT guess a ref or runner from the override's presence — every
	// override carries its own truthful identity (issue #462 phase-2 finding #2).
	sessionEnvironments map[session.SessionID]tool.Environment
	// sessionEnvironmentCloses owns the placement handle behind an environment
	// override when that handle must remain live with the override (notably ACP
	// exact reattachment). Replacement, CloseSession, and Service.Close each
	// detach it exactly once. Guarded by mu.
	sessionEnvironmentCloses map[session.SessionID]func() error

	// clientMCPSpecs holds the ORIGINAL client-supplied MCP server specs for a
	// session's lifetime, guarded by mu. The Service never threaded these through
	// a session-engine REBUILD (mode change, full enrollment freeze, or a
	// broker grant refresh) — callSessionEngine's specs argument was hardcoded nil
	// there — so a rebuild silently dropped every client-provided MCP tool. This
	// map closes that gap: written once at session creation (createPerSessionEngine)
	// and on an ACP client's session/load (LoadSessionWithMCP), read by
	// buildAndRegisterSessionEngineWithBrokerTools in place of nil. It is absent
	// for a session with no client MCP (the common case), present only entries
	// deleted on session removal (CloseSession, a failed create's rollback) or
	// full shutdown — never on a mere rebuild-attempt rollback, since the specs
	// remain valid for the session's surviving prior engine.
	clientMCPSpecs map[session.SessionID][]MCPServerSpec

	// reservedIDs holds caller-chosen session ids (WithSessionID) that are
	// mid-create: reserved under s.mu at the top of createSession and released
	// (defer) once the session is registered (per-session path) or persisted
	// (shared-engine path). It closes the WithSessionID collision TOCTOU — two
	// concurrent creates with the same id would both pass a check that only read
	// sessionEngines and released the lock before the slow factory call and the
	// separate registration. A create checks (and reserves) against BOTH
	// sessionEngines (live) AND reservedIDs (in-flight) under a single lock hold.
	// Guarded by s.mu.
	reservedIDs map[session.SessionID]struct{}

	// recoverNotices carries the pre-flight advisory message for a session that just
	// recovered from a PERMANENT failure. loadAndReopen stores the notice BEFORE
	// Recover() clears the permanence flag; RecoverNotice(id) returns it once and
	// deletes the entry, so it is emitted ONCE per recovery. The map is only ever
	// populated for StateFailed→idle transitions on permanently-failed sessions;
	// a transient failure stores nothing. It is a sync.Map (lock-free for the
	// common NOT-present read path in RecoverNotice — called at every run-entry).
	recoverNotices sync.Map

	// runEntryGenerations fences requests that were admitted before a Clear crossed
	// its cancellation boundary. Callers snapshot the generation before waiting on
	// per-session coordination and validate it after acquiring runEntryMu; Clear
	// advances it while holding runEntryMu and s.mu. Entries intentionally survive
	// source settlement so a later request for the same id can snapshot the new
	// generation and proceed while already-queued requests remain retired.
	// Guarded by s.mu.
	runEntryGenerations map[session.SessionID]uint64

	// resumeMu serializes the awaiting-approval resume DECISION per session id:
	// ApproveRun holds the per-session lock across the whole
	// (LookupRun-miss check → ResumeApproval → register) sequence, so two concurrent
	// Approves for the SAME awaiting session can never both spawn a resumed run. The
	// loser, on acquiring the lock, sees the now-registered live run via LookupRun and
	// routes its verdict to that run's channel (the same-process path) — the pending
	// tool executes EXACTLY ONCE. It is a keyedMutex, NOT s.mu, because the resume
	// sequence itself takes s.mu (engineAndEnvironmentFor / register) and Go mutexes are
	// not reentrant; a per-session lock also keeps unrelated sessions' resumes
	// concurrent. The keyedMutex frees a key once no caller holds it, so it never grows
	// unbounded.
	resumeMu keyedMutex

	// runEntryMu serializes the per-session RUN-ENTRY critical section (the
	// mode→model use-after-close guard): the engine-resolve (engineAndEnvironmentFor,
	// which may REBUILD/promote a per-session engine) + run launch + register sequence
	// is taken under this per-session lock by BOTH StartRunContent and (nested inside
	// resumeMu) resumeFromAwaiting. It guarantees a mode→model rebuild that displaces a
	// prior engine cannot run concurrently with another run-entry for the SAME id, so
	// the under-lock s.runs[id] re-check in buildAndRegisterSessionEngine is
	// AUTHORITATIVE: any racing run that obtained the prior engine has already completed
	// its register() (the lock is held until then), so the rebuild reliably observes it
	// live and ABORTS rather than closing an in-use engine's MCP transport. Per-session
	// (a keyedMutex, freed when no caller holds a key) so unrelated sessions never
	// serialize; lock order is resumeMu → runEntryMu (resumeFromAwaiting takes both;
	// StartRunContent takes only runEntryMu) so the two never deadlock.
	runEntryMu keyedMutex

	// replayedApprovals tracks the session ids whose learned-rule store has already
	// been repopulated from the durable EventLog this process lifetime.
	// loadAndReopen replays a session's allow-always verdicts AT MOST ONCE
	// per id: a session created live in this process never needs it, and a re-run of
	// an already-replayed session would only re-derive idempotent rules. Guarded by
	// s.mu.
	replayedApprovals map[session.SessionID]struct{}

	// heldLeases tracks the cross-process session leases this process currently
	// holds. A lease is acquired ONCE per session
	// on first run-entry (after the per-session runEntryMu) and held for the
	// session's life: a per-session renewer goroutine refreshes it, and CloseSession
	// / shutdown stop the renewer and Release it. Guarded by s.mu. Nil/empty when
	// Config.SessionLease is not wired (the byte-identical default).
	heldLeases map[session.SessionID]*heldLease
	// lostOwnership remembers that this Service definitively lost an id even after
	// the heavyweight heldLease/capability tombstones are removed at lifecycle
	// settlement. Cleared by explicit CloseSession teardown, by acquireLeaseCore's
	// bypassTombstone=true path (used only via acquireMutationLeaseForStaleSettle,
	// i.e. SettleIfStale/the StateRunning stale-session reconcile sweep) on a
	// genuine re-Acquire success, and by ReconcileLeaseLossTombstone (issue #1334)
	// on a genuine trial-Acquire success — the awaiting/cancelled counterpart:
	// onLeaseLost drives the session OUT of StateRunning as part of handling the
	// loss, so it can never become a StateRunning candidate again for the sweep
	// above to rediscover, and without ReconcileLeaseLossTombstone the tombstone
	// would stay permanent short of CloseSession or a process restart. Every other
	// caller (acquireLease/reaffirmLease with bypassTombstone=false) still fails
	// fast on it forever.
	lostOwnership map[session.SessionID]struct{}

	// scheduledRuns holds the scheduled runs in flight on this Service, by
	// their session, so each open of a run's broker session opens it from the
	// run's schedule (BeginScheduledRun).
	scheduledRuns scheduledRunRegistry

	// leaseLossMu serializes the THREE writers that touch a session id's
	// lostOwnership tombstone and the real backend calls around it (issue
	// #1334 panel review, two rounds): onLeaseLost's real Release, Reconcile
	// LeaseLossTombstone's trial Acquire+Release, and closeSessionLocal's
	// unconditional tombstone clear. onLeaseLost sets lostOwnership[id] and
	// unlocks s.mu well before it calls SessionLease.Release, and either the
	// composition-level sweep (a trial Acquire) or a concurrent CloseSession/
	// DeleteSession (an unconditional tombstone clear that unblocks the NEXT
	// real Acquire) can observe the tombstone and act while that Release is
	// still in flight — a same-id Acquire/Release overlap engine/port/lease.go's
	// CONCURRENCY contract explicitly leaves to the CALLER to prevent ("Calls
	// for the SAME id from one process are serialised by the caller"). A
	// conforming backend is not required to make that overlap safe. This is a
	// DEDICATED lock, never runEntryMu: onLeaseLost's own doc forbids taking
	// runEntryMu (lease loss cancels operations that may be holding it, so
	// waiting on it here could deadlock their cancellation), and this lock is
	// never held by any cancellation path, so acquiring it here carries no
	// such risk. closeSessionLocal is the one exception that already holds
	// runEntryMu (every caller does) before also taking leaseLossMu — a FIXED
	// order (runEntryMu → leaseLossMu) that introduces no cycle, since neither
	// onLeaseLost nor ReconcileLeaseLossTombstone ever takes runEntryMu. Held
	// for each function's ENTIRE body (a keyedMutex, freed once no caller
	// holds the key) so all three are strictly ordered relative to one
	// another for the same id: exactly one of loss-handling, trial-reconcile,
	// or close-teardown runs at a time, never interleaved mid-flight.
	leaseLossMu keyedMutex

	// leaseDisabled is set (once) when Config.SessionLease reports
	// ErrLeaseUnsupported: the seam never works on this backend, so the run-entry
	// gate stickily stops consulting it and degrades to the no-lease path (the
	// ErrPruneUnsupported sticky-disable precedent). Guarded by s.mu.
	leaseDisabled bool

	// leaseSweepDisabled is the SessionStale-specific sibling of leaseDisabled:
	// set (once) when a staleness-sweep trial lease Acquire reports
	// ErrLeaseUnsupported, it stickily disables the whole staleness sweep (not
	// just the one candidate) for the process lifetime, per issue #475 — a
	// per-candidate fallback to local-only liveness would reintroduce the
	// cross-replica unsoundness the lease check exists to prevent. Kept
	// separate from leaseDisabled because it gates a DIFFERENT seam (the
	// staleness sweep, not run-entry acquisition) with its own diagnostic.
	// Shared with ReconcileLeaseLossTombstone (issue #1334), which runs the
	// SAME kind of trial-Acquire probe against the SAME backend. Guarded by
	// s.mu.
	leaseSweepDisabled bool

	// draining is the cloud-native drain gate (mecak8s): once armed by
	// Drain, acquireLease rejects new run-entries with ErrUnavailable so a
	// shutting-down replica steers new traffic to a survivor within the
	// termination grace period. It starts false (the byte-identical default), so
	// mecated and an undrained mecak8s are unaffected. Read with atomic.Load in
	// the run-entry hot path (no s.mu).
	draining atomic.Bool

	// shutdownCancel is called at the START of Close to signal shutdown; currently
	// it also owns detached acknowledgement-only control relays. Kept as a
	// one-time idempotent signal.
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	// drainCtx ends when Drain arms, stopping run entries' executor waits.
	drainCtx    context.Context
	drainCancel context.CancelFunc
	// executorWait overrides runWaitDeadline in tests.
	executorWait time.Duration

	// detachedControlMu closes acknowledgement-only resumed-run admission before
	// Close waits for detachedControlWG. Every accepted relay adds itself while
	// holding this mutex BEFORE its run is published, so Add can never race a
	// zero-count Wait and Close cannot return while an admitted relay still owns
	// a run, recorder, or lease.
	detachedControlMu     sync.Mutex
	detachedControlWG     sync.WaitGroup
	detachedControlClosed bool

	// titleCoordinator owns bounded asynchronous title work outside chat runs.
	// It is nil when title generation is unavailable.
	titleCoordinator *titleCoordinator

	// schedMgr is the embedded store-shaped schedule manager: the
	// single truth the Service's nine port.ScheduleManager methods +
	// EmitScheduleEvent + GetFire delegate to. Constructed in NewService from
	// cfg.ScheduleManager (the pre-Service path composition hands in) OR
	// self-constructed from cfg.Store (the legacy test path + any caller that
	// does not pre-construct). nil when the store backs no ScheduleStore (the
	// honest no-scheduling path, matching ServerCapabilities.Scheduling). The
	// manager holds the cadence floor, the late-set in-process scheduler, the
	// durable EventLog, diagnostics, and the SHARED model-inventory pointer.
	schedMgr *scheduleManager

	// cleanupTokenKey signs opaque caller/scope/generation-bound confirmation
	// handles; cleanupPlans and cleanupJobs retain bounded payloads/projections for
	// apply and management inspection during this process lifetime. Guarded by s.mu.
	cleanupTokenKey [32]byte
	cleanupPlans    map[string]cleanupTokenPayload
	cleanupJobs     map[string]cleanupJobRecord

	// subscriptions is the per-session live event subscription registry:
	// a connected client (e.g. the embedded server's mecatui) holds
	// open a per-session merged stream over the session's runs via Subscribe, and
	// PublishSessionEvent fans events to every subscriber for that session ID.
	// Guarded by subMu (a SEPARATE RWMutex from s.mu — a PublishSessionEvent in a
	// delivery-run goroutine must not contend with the run/registry hot path). A
	// publisher holds RLock through its non-blocking sends, so unsubscribe and Close
	// can close only after every active publisher has finished with the channel.
	// A subscriber is a non-blocking channel; on a full channel the event is dropped
	// (drain-to-discard — a dead client never wedges the delivery run). Cleaned up
	// by the subscriber's returned unsubscribe func; all remaining subscriptions are
	// closed at Close. subscriptionsClosed permanently rejects new registrations
	// after shutdown begins.
	subMu               sync.RWMutex
	subscriptions       map[session.SessionID]map[int64]chan session.Event
	subNextID           int64
	subscriptionsClosed bool

	// watches is the per-session DURABLE watch registry: every
	// attached WatchSessionEvents reader, so a failed durable append can terminate
	// the ones in THIS process with a delivery gap (the append-gap guaranteed tier)
	// and shutdown can stop them all.
	//
	// It is deliberately NOT the subscriptions registry above, and the difference
	// is the whole feature. A subscription is an in-memory fan-out that DROPS for
	// a slow client; a watch reads the durable log itself, so it is
	// cross-process-capable, resumable from a cursor, and terminated — never
	// silently dropped — when it falls behind. The Service holds only what it
	// needs to stop a watcher and to tell it why: a watch's position, filter, and
	// buffer live with its own goroutine, so a failing appender's walk of this map
	// stays cheap on the relay thread.
	//
	// Guarded by watchMu, a THIRD mutex for the same reason subMu is a second one:
	// appendEvent walks this map on the relay thread and must not contend with the
	// run/registry hot path. watchesClosed permanently rejects new attachments
	// after shutdown begins, so no pump goroutine outlives the Service.
	watchMu       sync.Mutex
	watches       map[session.SessionID]map[*watchRegistration]struct{}
	watchesClosed bool

	// cursorLog is cfg.EventLog narrowed to the cursor seam, or nil when the
	// configured backend does not implement it.
	//
	// Resolved ONCE at construction rather than type-asserted per call: the backend
	// cannot change at runtime, and appendEvent is on the relay hot path (every
	// coalesced delta chunk of every turn goes through it). A nil here is the
	// honest "this deployment cannot serve a watch" signal both appendEvent and
	// watchLog read.
	cursorLog port.CursorEventLog
}

// heldLease is one process-held session lease plus the cancel that stops its
// renewer goroutine. The lease VALUE is refreshed in place by the renewer (under
// s.mu) so the latest token/expiry is what a Release sends.
type heldLease struct {
	lease  port.Lease
	ctx    context.Context
	cancel context.CancelFunc
	valid  bool
}

// sessionEngine couples a per-session engine (built over that session's
// client-provided MCP servers) with the close func that tears down its MCP
// manager. It is registered by CreateSessionWithMCP and released by CloseSession
// (and by the Service's own Close). StartRun prefers it over the shared engine
// for the owning session id.
type sessionEngine struct {
	engine *agent.Engine
	// caps is the session's resolved input capability (catalog ∩ adapter), computed
	// in composition and echoed verbatim on CreateSessionResponse.session_capabilities
	// via SessionCapabilities. Never recomputed here — the composition is the single
	// source so the per-session echo cannot drift from the ListModels view.
	caps port.ProviderCapabilities
	// providerID/modelID are the session's EFFECTIVE provider+model IDENTITY (catalog/
	// registry resolution), computed in composition and echoed verbatim on
	// CreateSessionResponse.resolved_model via ResolvedModel. The context WINDOW is NOT
	// frozen here — ResolvedModel resolves it live-first at call time via the SAME
	// resolver the engine reads (resolve-at-use), so the echo and the running engine
	// can never diverge after a live-catalog swap. Same single-source discipline as caps.
	providerID string
	modelID    string
	// reasoningEffort is the session's EFFECTIVE reasoning-effort token,
	// "" when unset. Stamped from SessionEngineResult.ReasoningEffort and echoed
	// verbatim on resolved_model via ResolvedModel — never recomputed. Same single-
	// source discipline as providerID/modelID.
	reasoningEffort string
	// requestedReasoningEffort is stamped from
	// SessionEngineResult.RequestedReasoningEffort, the same way.
	requestedReasoningEffort string
	// builtForMode is the session PermissionMode this engine's model was RESOLVED FOR
	// (mode→model re-resolution). Stamped from SessionEngineResult.BuiltForMode at every
	// construction site (create, rehydrate, mode-rebuild) — the SAME single source the
	// composition factory echoes. engineAndEnvironmentFor compares it against the loaded
	// session's current Mode: a mismatch means the session switched plan↔execute since
	// the engine was built, so the model is stale and the engine is rebuilt through the
	// shared buildAndRegisterSessionEngine path (the run-entry seam, between turns). The
	// empty value means "no mode pin" (a factory that does not stamp a mode) and
	// never triggers a rebuild.
	// runtimeRevision tags the immutable direct-MCP generation used to build the
	// catalog. It is not a lease; the root run owns the operation pin.
	runtimeRevision uint64
	builtForMode    session.PermissionMode
	// builtFor is the selector this engine was built for; nil when the
	// registration did not record one. Run entry compares it with the session's
	// stored selector, as it compares builtForMode with the mode, so a switch
	// that changed the labels rebuilds the engine before the next turn.
	builtFor *ProviderSelector
	close    func() error
	// completedRef names the completed workspace enrollment whose frozen
	// catalogue this engine was built with; zero when it was built with any
	// other tools. Guarded by Service.mu.
	completedRef brokercontract.WorkspaceEnrollmentRef
	// lastUsed is when this process last registered or ran on this engine. It
	// orders reclamation of engines this process does not own
	// (session_engine_reclaim.go). Guarded by Service.mu.
	lastUsed time.Time
}

// runState couples an in-flight *agent.Run with the live *session.Session the
// engine mutates in place, so the Service can persist the current session state
// (e.g. on entering awaiting, or at run end) without re-loading from the store.
//
// awaiting is an atomic flag that Persist sets when the session is StateAwaiting
// — i.e. the run is parked on a permission ask and a durable StateAwaiting
// snapshot has been persisted (the relay's Persist-on-ask). Close uses it to
// protect that snapshot before cancelling the local run in memory; the terminal
// relay must not overwrite the resumable handoff with cancelled. Reading the live
// sess.State from Close would race the engine loop's mutation, so this flag is the
// race-free signal (Persist reads sess.State only when the loop is parked/done —
// see Persist's doc). A fire-driven run (no wire relay) never marks it and has no
// durable awaiting snapshot to preserve.
type runState struct {
	run  *agent.Run // guarded by Service.mu; nil until admission promotion
	sess *session.Session
	// cancelling is guarded by Service.mu. Clear marks the exact registered
	// lifecycle before signalling cancellation so no approval, steer, or admission
	// promotion can restart work across the irreversible clear boundary.
	cancelling bool
	// resumeAdmission distinguishes the provisional lifecycle installed by
	// resumeFromAwaiting from ordinary prompt/retry admission. A concurrent approval
	// must wait for the former under resumeMu instead of treating its nil run as a
	// terminal registry entry.
	resumeAdmission bool
	// admissionCancel is non-nil until the provisional run-entry has atomically
	// promoted to a real agent.Run. Drain and lease loss cancel it before any
	// provider/tool work can start.
	admissionCancel context.CancelFunc
	// runContextStop releases the lease-linked launch context after the promoted
	// run has settled. It must outlive the run-entry call itself.
	runContextStop context.CancelFunc
	// operationRelease drains the immutable direct-MCP runtime pin acquired at
	// run admission. It is independent from engine cache lifetime.
	operationRelease     func()
	execution            ExecutionRunHandle
	executionMu          sync.Mutex
	executionClosed      bool
	executionRenewCancel context.CancelFunc
	executionRenewDone   chan struct{}
	executionTeardown    sync.Once
	awaiting             atomic.Bool
	// titleRevision is the last title metadata revision successfully persisted and
	// published for this run. It starts from the admitted durable snapshot so
	// prompt-ingress changes publish only after their save succeeds.
	titleRevision uint64
	// persistMu makes admission of the durable awaiting save and drain's
	// awaiting/non-awaiting decision one lifecycle transaction. Live approval
	// and cancellation signals cross the same barrier: they either wait for an
	// admitted awaiting save, or mark the pending ask stale before waking the
	// engine so a delayed relay never snapshots a concurrently-resuming session.
	// Backend calls admitted before invalidation may still complete.
	persistMu sync.Mutex
	// These fields are guarded by persistMu. They close the delivery race when a
	// control reaches a detached/background run after the engine emitted an ask but
	// before its relay starts Persist. exactApprovalContexts carries only accepted
	// exact verdicts to their matching appends; in-stream resolutions never add one.
	resolvedAskID         string
	awaitingAskID         string
	exactApprovalContexts map[string]context.Context
	acceptedApproval      *agent.ApprovalResolution
	cancelSignaled        bool
	// terminalEventAdmitted prevents drain from preserving an old awaiting
	// snapshot while a terminal append is in flight, even if that append fails.
	// Guarded by persistMu; it is not an owner-cancellation signal.
	terminalEventAdmitted bool
	// planContinuation reserves one detached relay before an exact plan allow is
	// consumed. The terminal relay transfers this ownership to the proceed run.
	// Guarded by Service.mu.
	planContinuation *planContinuation
	// serverOwnedPlanContinuation is fixed at public run admission. It gates live
	// exact plan verdicts and excludes in-stream plan verdicts on that run.
	serverOwnedPlanContinuation bool
	// preserveDurable prevents a shutdown-cancelled local awaiting run from
	// overwriting the already-durable PendingAsk handoff point. preservedAskID is
	// guarded by persistMu and identifies the matching retraction that belongs to
	// that process-local shutdown.
	preserveDurable atomic.Bool
	preservedAskID  string
	settled         chan struct{}
	settledOnce     sync.Once
	// removeCapabilityOnSettle retains denial when normal teardown releases a
	// lease while stale run references are still unwinding.
	removeCapabilityOnSettle bool
}

func (st *runState) approvalRun() *agent.Run {
	if st.cancelling {
		return nil
	}
	return st.run
}

// recordExactApprovalContext is called only after an exact live control has
// atomically consumed its ask, while persistMu is held.
func (st *runState) recordExactApprovalContext(ctx context.Context, askID string) {
	if st.exactApprovalContexts == nil {
		st.exactApprovalContexts = make(map[string]context.Context)
	}
	st.exactApprovalContexts[askID] = detachFromRequest(context.WithoutCancel(ctx))
}

// keyedMutex is a map of per-key mutexes with reference counting, so a caller can
// serialize work per key (here: per session id) without a process-wide lock and
// without the key map growing unbounded — a key's entry is removed once the last
// holder unlocks. It is used to make the awaiting-approval resume decision atomic per
// session (see Service.resumeMu): only one ResumeApproval is ever spawned for a given
// awaiting session even under concurrent Approve calls.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[session.SessionID]*keyedMutexEntry
}

type keyedMutexEntry struct {
	mu   sync.Mutex
	refs int
}

// lock acquires the per-key lock and returns an unlock func that releases it and
// drops the key when no other caller holds it. The pattern is: ref under the guard,
// then block on the per-key mutex OUTSIDE the guard (so distinct keys never serialize
// and the guard is never held across the contended wait).
func (k *keyedMutex) lock(key session.SessionID) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[session.SessionID]*keyedMutexEntry)
	}
	e, ok := k.locks[key]
	if !ok {
		e = &keyedMutexEntry{}
		k.locks[key] = e
	}
	e.refs++
	k.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.release(key, e)
	}
}

// tryLock is lock without the wait: it reports false, holding nothing, when
// another caller holds key. Background reclamation uses it so it never waits
// behind (or inverts the order of) a request already serialized on that key.
func (k *keyedMutex) tryLock(key session.SessionID) (func(), bool) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[session.SessionID]*keyedMutexEntry)
	}
	e, ok := k.locks[key]
	if !ok {
		e = &keyedMutexEntry{}
		k.locks[key] = e
	}
	e.refs++
	k.mu.Unlock()

	if !e.mu.TryLock() {
		k.release(key, e)
		return nil, false
	}
	return func() {
		e.mu.Unlock()
		k.release(key, e)
	}, true
}

func (k *keyedMutex) release(key session.SessionID, e *keyedMutexEntry) {
	k.mu.Lock()
	e.refs--
	if e.refs == 0 {
		delete(k.locks, key)
	}
	k.mu.Unlock()
}

// normalizeServerImplementation admits only a stable, non-identifying composition
// family token for GetServerInfo. All other input is intentionally indistinguishable.
func normalizeServerImplementation(value string) string {
	if len(value) == 0 || len(value) > 64 || value[0] < 'a' || value[0] > 'z' {
		return "unknown"
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		if c == '-' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		return "unknown"
	}
	return value
}

// checkRequiredConfig refuses a cfg missing a required dependency, or one that
// would fail every request of some kind instead of failing at startup. An
// identity broker requires the references of its definitions: every agent
// would otherwise register by name only, which the broker refuses, so every
// run would fail at run entry. Ownership enforcement requires a store that
// creates atomically: every create would otherwise fail. A placement provider
// must reattach: every prompt and every reload of a saved session resolves its
// placement through Reattach, and the binder never falls back to Bind.
func checkRequiredConfig(cfg Config) error {
	switch {
	case cfg.Engine == nil:
		return fmt.Errorf("%w: Engine is required", ErrConfig)
	case cfg.Store == nil:
		return fmt.Errorf("%w: Store is required", ErrConfig)
	case cfg.IdentityBroker != nil && len(cfg.IdentityDefinitions) == 0:
		return fmt.Errorf("%w: IdentityDefinitions is required with IdentityBroker", ErrConfig)
	case cfg.OwnershipEnforced && !port.SupportsSessionCreate(cfg.Store):
		return fmt.Errorf("%w: ownership enforcement requires a session store with atomic create capability", ErrConfig)
	}
	return nil
}

// NewService validates cfg and constructs a Service.
//
// A host outside this repository needs, at least: Engine (the shared engine),
// Store, PlacementProvider (Bind and Reattach) and PlacementScope. Every other field is optional and its zero value turns its
// feature off; GetCompatibilityInfo then reports that feature as off. Set
// SharedEngineRoot to the workspace root the shared Engine was assembled for:
// every session whose placement root differs from it is built through
// SessionEngine, so a host that leaves it empty needs a SessionEngine for every
// create. Set DefaultResolvedModel and DefaultCapabilities to what the shared
// Engine runs, because the server echoes them and never recomputes them.
//
// NewService returns an error wrapping ErrConfig for a configuration that could
// not serve: a missing Engine, Store, PlacementProvider or PlacementScope;
// IdentityBroker without IdentityDefinitions; and OwnershipEnforced with a Store that cannot create
// atomically (see port.SupportsSessionCreate).
func NewService(cfg Config) (*Service, error) {
	if err := checkRequiredConfig(cfg); err != nil {
		return nil, err
	}
	placementBinder, err := configuredPlacementBinder(cfg)
	if err != nil {
		return nil, err
	}
	cfg.ServerImplementation = normalizeServerImplementation(cfg.ServerImplementation)
	if err := normalizeDefaultMode(&cfg); err != nil {
		return nil, err
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.AuthorizationTimer == nil {
		cfg.AuthorizationTimer = func(delay time.Duration, f func()) AuthorizationTimer { return time.AfterFunc(delay, f) }
	}
	if cfg.NewID == nil {
		cfg.NewID = randomID
	}
	if cfg.MaxTeams <= 0 {
		cfg.MaxTeams = defaultMaxTeams
	}
	if cfg.MaxSessionEngines <= 0 {
		cfg.MaxSessionEngines = defaultMaxSessionEngines
	}
	if cfg.SessionEngineIdleTimeout == 0 {
		cfg.SessionEngineIdleTimeout = defaultSessionEngineIdleTimeout
	}
	if cfg.Diagnostics == nil {
		cfg.Diagnostics = port.NopDiagnostics{}
	}
	if cfg.MutationCapability == nil {
		cfg.MutationCapability = NewSessionMutationCapability(cfg.SessionLease != nil)
	}
	cfg.IdentityAgents = identityAgentsFor(cfg)
	if cfg.SessionLease != nil {
		if cfg.LeaseTTL <= 0 {
			cfg.LeaseTTL = defaultLeaseTTL
		}
		if cfg.LeaseRenewInterval <= 0 {
			cfg.LeaseRenewInterval = cfg.LeaseTTL / 3
		}
		if cfg.LeaseRenewInterval <= 0 {
			cfg.LeaseRenewInterval = cfg.LeaseTTL // tiny-TTL guard: never a zero ticker.
		}
	}
	var cleanupTokenKey [32]byte
	if _, err := rand.Read(cleanupTokenKey[:]); err != nil {
		return nil, fmt.Errorf("server: initialize cleanup token signer: %w", err)
	}
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	drainCtx, drainCancel := context.WithCancel(context.Background())
	svc := &Service{
		cfg:                      cfg,
		placementBinder:          placementBinder,
		shutdownCtx:              shutdownCtx,
		drainCtx:                 drainCtx,
		drainCancel:              drainCancel,
		attachedPlacements:       make(map[session.EnvironmentRef]*servicePlacementAttachment),
		shutdownCancel:           shutdownCancel,
		runs:                     make(map[session.SessionID]*runState),
		teams:                    make(map[string]*teamState),
		reviewDetails:            configuredReviewDetailRegistry(cfg.ReviewDetails),
		sessionEngines:           make(map[session.SessionID]*sessionEngine),
		instructionSnapshots:     make(map[session.SessionID]liveInstructionSnapshot),
		brokerAttachments:        make(map[session.SessionID]brokercontract.Attachment),
		authorizationExpiry:      make(map[session.SessionID]*authorizationExpiry),
		leaseHolds:               make(map[session.SessionID]*leaseHoldCount),
		sessionEnvironments:      make(map[session.SessionID]tool.Environment),
		sessionEnvironmentCloses: make(map[session.SessionID]func() error),
		clientMCPSpecs:           make(map[session.SessionID][]MCPServerSpec),
		reservedIDs:              make(map[session.SessionID]struct{}),
		runEntryGenerations:      make(map[session.SessionID]uint64),
		replayedApprovals:        make(map[session.SessionID]struct{}),
		heldLeases:               make(map[session.SessionID]*heldLease),
		lostOwnership:            make(map[session.SessionID]struct{}),
		cleanupTokenKey:          cleanupTokenKey,
		cleanupPlans:             make(map[string]cleanupTokenPayload),
		cleanupJobs:              make(map[string]cleanupJobRecord),
		subscriptions:            make(map[session.SessionID]map[int64]chan session.Event),
	}
	svc.titleCoordinator = buildTitleCoordinator(svc, cfg)
	// Narrow the durable log to the cursor seam once. A backend that
	// does not implement it leaves this nil, and the watch surface reports the
	// feature unsupported rather than degrading to a full replay.
	if cfg.EventLog != nil {
		if cl, ok := cfg.EventLog.(port.CursorEventLog); ok {
			svc.cursorLog = cl
		}
	}
	// Standalone fixtures retain a local status snapshot; Build reads its owner.
	var statusSeed []*mecatlv1.ProviderStatus
	svc.providerStatus.Store(&statusSeed)
	// Construct the embedded schedule manager: the store-shaped
	// create/read/update/fire seam. Composition hands a pre-Service manager via
	// cfg.ScheduleManager (constructed from the store BEFORE buildEngine); the
	// Service adopts it and LATE-BINDS its own models pointer onto the manager
	// (the model-inventory is a late-bound atomic field — the manager is
	// resolvable before buildEngine; the pointer is created here, seeded from
	// cfg.Models). This keeps ONE models pointer: SetModels swaps the Service's
	// atomic, and the manager's selector validation reads the SAME atomic — no
	// second copy, so a live-catalog refresh reflects on the next create. When
	// cfg.ScheduleManager is nil (the legacy test path + any caller that does
	// not pre-construct), the Service self-constructs one from cfg.Store — a
	// store that backs no ScheduleStore (the in-memory memstore) yields a nil
	// manager (the honest no-scheduling path, matching
	// ServerCapabilities.Scheduling). The legacy cfg.Scheduler field, when set,
	// is late-attached onto the manager (the byte-identical legacy
	// attach-at-construction path; composition normally attaches via
	// SetScheduler after NewService).
	if cfg.ScheduleManager != nil {
		svc.schedMgr = cfg.ScheduleManager
	} else {
		svc.schedMgr = NewScheduleManager(ScheduleManagerConfig{
			Store:             cfg.Store,
			Now:               cfg.Now,
			Models:            &svc.models,
			ModelInventory:    cfg.ModelInventory,
			Diagnostics:       cfg.Diagnostics,
			OwnershipEnforced: cfg.OwnershipEnforced,
		})
	}
	svc.bindModelInventory()
	svc.wireScheduleManager(cfg)
	return svc, nil
}

func (s *Service) bindModelInventory() {
	if s.cfg.ModelInventory != nil {
		if s.schedMgr != nil {
			s.schedMgr.inventory = s.cfg.ModelInventory
		}
		return
	}
	seed := s.cfg.Models
	s.models.Store(&seed)
	if s.schedMgr != nil {
		s.schedMgr.setModelsPointer(&s.models)
	}
}

func (s *Service) placementDiscoveryAvailable() bool {
	_, ok := s.cfg.PlacementProvider.(PlacementDiscoverer)
	return ok
}

// BindPlacement atomically authorizes and resolves a placement through the
// deployment provider. The caller principal comes only from the authenticated
// context and the scope only from trusted composition; neither is supplied by
// the selector or inferred from possession of its opaque ID.
func (s *Service) BindPlacement(ctx context.Context, selector PlacementSelector, operation PlacementOperation) (PlacementBinding, error) {
	if s == nil || s.placementBinder == nil {
		return PlacementBinding{}, fmt.Errorf("%w: no PlacementProvider is configured", ErrConfig)
	}
	binding, err := s.placementBinder.Bind(ctx, PlacementBindRequest{
		Selector:  selector,
		Principal: session.PrincipalFromContext(ctx),
		Scope:     s.cfg.PlacementScope,
		Operation: operation,
	})
	if err != nil {
		s.logPlacementProviderError(ctx, "bind", err)
	}
	return binding, err
}

// ReattachPlacement authorizes and resolves the exact persisted environment
// identity. It never invokes Bind and therefore cannot follow a changed default.
func (s *Service) ReattachPlacement(ctx context.Context, ref session.EnvironmentRef) (PlacementBinding, error) {
	return s.reattachPlacement(ctx, ref, "")
}

// ReattachPlacementForBinding supplies the durable session reference identity
// required by allocating remote providers.
func (s *Service) ReattachPlacementForBinding(ctx context.Context, ref session.EnvironmentRef, bindingID session.SessionID) (PlacementBinding, error) {
	return s.reattachPlacement(ctx, ref, bindingID)
}

func (s *Service) reattachPlacement(ctx context.Context, ref session.EnvironmentRef, bindingID session.SessionID) (PlacementBinding, error) {
	if s == nil || s.placementBinder == nil {
		return PlacementBinding{}, fmt.Errorf("%w: no PlacementProvider is configured", ErrFailedPrecondition)
	}
	binding, err := s.placementBinder.Reattach(ctx, PlacementReattachRequest{
		Ref: ref, Principal: session.PrincipalFromContext(ctx), Scope: s.cfg.PlacementScope, BindingID: bindingID,
	})
	if err != nil {
		s.logPlacementProviderError(ctx, "reattach", err)
		return PlacementBinding{}, err
	}
	return binding, nil
}

func (s *Service) schedulePlacementScope() PlacementScope {
	return s.cfg.PlacementScope
}

// ReattachPlacementInScope requires the durable schedule scope to match this
// deployment before reauthorizing and resolving the exact persisted ref.
func (s *Service) ReattachPlacementInScope(ctx context.Context, ref session.EnvironmentRef, scope string) (PlacementBinding, error) {
	if s == nil || scope == "" || PlacementScope(scope) != s.schedulePlacementScope() {
		return PlacementBinding{}, fmt.Errorf("%w: scheduled placement scope changed", ErrFailedPrecondition)
	}
	return s.ReattachPlacement(ctx, ref)
}

// wireScheduleManager attaches the post-construction seams the schedule manager
// can only receive once the Service exists. Both are no-ops without a manager.
func (s *Service) wireScheduleManager(cfg Config) {
	if s.schedMgr == nil {
		return
	}
	if cfg.Scheduler != nil {
		s.schedMgr.SetScheduler(cfg.Scheduler)
	}
	// Exact placement is private durable state. Install the resolver on every
	// schedule-capable Service; it binds the deployment default for out-of-band
	// creates and reauthorizes an invoking session's exact ref.
	s.schedMgr.setPlacementForCreate(s.resolveSchedulePlacement)
	s.schedMgr.setPlacementDeleter(s.deleteSchedulePlacement)
	// Deleting a schedule calls the broker only where schedule grants can be
	// issued; elsewhere delete is as it was without a broker.
	if cfg.IdentityBroker != nil && cfg.ScheduleSetup.Enabled {
		s.schedMgr.setGrantRevoker(s.revokeScheduleForDelete)
		// The Schedule tool reads a new schedule's setup status to ask its
		// owner to set it up in the conversation.
		s.schedMgr.setSetupStatusReader(s.scheduleSetupStatus)
	}
}

// SetModels swaps the standalone inventory when Config.ModelInventory is nil.
// It cannot write a Build-owned inventory. Nil stores an empty slice.
func (s *Service) SetModels(models []*mecatlv1.ModelInfo) {
	if models == nil {
		models = []*mecatlv1.ModelInfo{}
	}
	if s.cfg.ModelInventory != nil {
		return // Build-owned inventories have no compatibility writer.
	}
	s.models.Store(&models)
}

// currentModels returns the live model inventory pointer's contents (never nil
// after NewService). It is the single internal read used by ListModels and the
// ModelSelection capability so they cannot disagree.
func (s *Service) currentModels() []*mecatlv1.ModelInfo {
	if s.cfg.ModelInventory != nil {
		return s.cfg.ModelInventory.CurrentModelSnapshot().Models
	}
	if p := s.models.Load(); p != nil {
		return *p
	}
	return nil
}

// SetProviderStatus swaps standalone status rows when ModelInventory is nil.
// It cannot write a Build-owned publication. Nil stores an empty slice.
func (s *Service) SetProviderStatus(status []*mecatlv1.ProviderStatus) {
	if s.cfg.ModelInventory != nil {
		return
	}
	if status == nil {
		status = []*mecatlv1.ProviderStatus{}
	}
	s.providerStatus.Store(&status)
}

// ProviderStatuses is the status-only projection for Go callers. Wire handlers
// use ListModelSnapshot so models and statuses share one captured generation.
func (s *Service) ProviderStatuses() []*mecatlv1.ProviderStatus {
	if s.cfg.ModelInventory != nil {
		return s.cfg.ModelInventory.CurrentModelSnapshot().ProviderStatus
	}
	if p := s.providerStatus.Load(); p != nil {
		return *p
	}
	return nil
}

// SetModelsRefresher installs the optional bounded demand callback. Composition
// owns provider eligibility, active attempts and cooldown; nil leaves list reads
// pure. The callback is wired once when any available provider has a lister.
func (s *Service) SetModelsRefresher(fn func(context.Context)) {
	s.modelsRefresher.Store(&fn)
}

// ErrNoActiveRun is returned by Approve/Cancel when the session exists (possibly
// loaded from the store after a restart) but has no in-flight run in this process to
// deliver the control to AND nothing to resume. The session state is still loadable
// via GetSession.
//
// An Approve/Deny against a runless AWAITING session does not return
// ErrNoActiveRun: it re-enters the loop AT the ask and resumes
// (resumeFromAwaiting). For Approve/Deny, ErrNoActiveRun means "the session exists
// but is in a terminal/idle state with nothing to resume" — idle, completed,
// cancelled, or failed. A failed/cancelled session recovers only through a NEW
// prompt (loadAndReopen → Recover/Interrupt), never through the approve seam.
// Cancel returns it in every state with no live run to cancel.
var ErrNoActiveRun = errors.New("server: no active run for session")

// CreateSessionOption is a variadic option applied to a CreateSession* call
// (the Go options idiom — NOT a method-signature widening). The only option
// today is WithSessionID, which lets a caller (the scheduler fire path) mint a
// session under a CALLER-chosen id instead of the Service's NewID generator.
// Unknown options from future callers are a no-op.
type CreateSessionOption func(*createSessionOpts)

// createSessionOpts is the resolved options struct a CreateSessionOption writes
// into. The zero value is the byte-identical no-option path. idSet distinguishes
// "WithSessionID was called (possibly with an empty id, which is rejected)" from
// "WithSessionID was never called" — both leave id == "".
type createSessionOpts struct {
	execution ExecutionSelection
	// capabilities is execution.Capabilities after validation, sorted.
	capabilities []string
	id           session.SessionID
	idSet        bool
	// sourceSessionID, when non-empty, seeds the new session's conversation
	// history from the named source session (issue #20, model-switch carryover).
	// Validated + snapshotted in createSession via validateCarryover BEFORE the
	// first Store.Save so the seeded history is persisted. Empty = no carryover
	// (byte-identical default).
	sourceSessionID session.SessionID
	// owner overrides the context principal as the created session's owner.
	// ownerSet distinguishes "WithOwner was called
	// (possibly with nil — an explicitly ownerless session)" from "never
	// called", which falls back to session.PrincipalFromContext.
	owner    *session.Principal
	ownerSet bool
	// scheduled is set only by the trusted scheduler composition path. Public
	// create requests have no field that can populate it.
	scheduled *session.SessionRelationship
	// debugTargetID binds a separate debug session to one authorized target.
	debugTargetID          session.SessionID
	debugTargetIncarnation session.IncarnationID
	debugMCPServers        []string
	// clientMCP are the client-provided MCP servers to mount for this session,
	// already classified AND policy-checked by Service.ClientMCPFromWire. Empty is
	// the byte-identical shared-engine path.
	clientMCP []MCPServerSpec
	// clientMCPStrict requires every server in clientMCP to actually connect, or
	// the create fails with ErrClientMCPUnreachable. Set only by WithClientMCP,
	// which is the wire path's only entry — the ACP path keeps composition's
	// best-effort mount. See verifyClientMCPMounted.
	clientMCPStrict bool
	// placement is a trusted, already-reauthorized exact binding supplied only by
	// server composition (scheduled fire). It bypasses default placement binding.
	placement *PlacementBinding
	// placementEnvironmentOverride preserves a caller-decorated environment after
	// publication even when the provider has no detachable attachment. ACP editor
	// buffers are the only such create-time override.
	placementEnvironmentOverride bool
	// agentDefinitionName persists the root's AgentDef binding and selects the
	// dedicated factory's catalog, limits, and permission-mode restrictions.
	// Empty uses the ordinary session path.
	agentDefinitionName string
}

// WithSessionID overrides the session id a CreateSession* call mints. When set,
// the id MUST be non-empty and MUST NOT collide with a live per-session engine
// (the sessionEngines map); a collision is rejected with ErrInvalidArgument.
// An empty id is rejected. When no WithSessionID option is passed, the existing
// NewID path is byte-identical. It is the seam the scheduler fire path
// uses to mint "sched--"-prefixed fire-session ids.
func WithSessionID(id session.SessionID) CreateSessionOption {
	return func(o *createSessionOpts) { o.id, o.idSet = id, true }
}

// WithPlacementBinding supplies a trusted exact binding already reauthorized by
// composition. It is intended for scheduled fire only; public transports cannot
// construct or select it.
func WithPlacementBinding(binding PlacementBinding) CreateSessionOption {
	return func(o *createSessionOpts) { o.placement = &binding }
}

// WithSourceSession seeds a NEW session's conversation history from the named
// source session (issue #20: model-switch context carryover). The source is
// loaded through the run-entry funnel (loadAndReopen recovers terminal states
// to idle), snapshotted via session.ForkSnapshot (a deep copy with trailing
// unanswered tool calls stripped), and seeded into the new session BEFORE its
// first Store.Save via session.SeedHistory. Carryover is ALWAYS allowed across
// providers: a SAME-provider carryover replays the history verbatim (blobs
// intact, warm cache); a CROSS-provider carryover seeds a provider-neutral copy
// (session.StripProviderState clears Reasoning/ProviderPhase/ItemID). A source
// that is still running/awaiting is rejected with ErrFailedPrecondition. Empty
// (no option) is the byte-identical no-carryover path.
func WithSourceSession(id session.SessionID) CreateSessionOption {
	return func(o *createSessionOpts) { o.sourceSessionID = id }
}

// WithDebugTarget creates a dedicated debug session bound to id. The target is
// authorized through the ordinary absence-shaped ownership seam and is only
// loaded for validation; its state and conversation are never changed or copied.
func WithDebugTarget(id session.SessionID) CreateSessionOption {
	return func(o *createSessionOpts) { o.debugTargetID = id }
}

// WithDebugMCP selects already-configured server-global MCP servers for a debug
// session. Names are validated at the create boundary and no connection details
// cross this seam.
func WithDebugMCP(names []string) CreateSessionOption {
	return func(o *createSessionOpts) { o.debugMCPServers = append([]string(nil), names...) }
}

// WithAgentDefinitionName persists a root's named AgentDef binding (ADR 0353).
// The dedicated factory resolves the name and provider/model, builds the restricted
// catalog, and clamps limits and permission mode. Empty uses the ordinary path.
func WithAgentDefinitionName(name string) CreateSessionOption {
	return func(o *createSessionOpts) { o.agentDefinitionName = name }
}

// ClientMCPGrant is a DECIDED client-MCP result: specs that have passed the shared
// classifier AND this deployment's policy gate. Only Service.ClientMCPFromWire
// mints a non-empty one, because specs is unexported — so the invariant is carried
// by the TYPE rather than by a doc comment asking callers to behave.
//
// That matters because WithClientMCP and the CreateSession* entries are all
// exported: before this, any in-process caller (the scheduler, a future
// composition root, a later refactor of the ACP adapter) could construct the
// option from raw specs and bypass both the classifier and the gate. A
// ClientMCPGrant{} built outside this package is EMPTY, which is inert — the
// worst a bypass attempt achieves is a session with no client MCP, never an
// unvalidated mount.
type ClientMCPGrant struct {
	specs []MCPServerSpec
}

// IsEmpty reports whether the grant carries no servers — either because the
// request declared none, or because it is a zero value built outside this package.
func (g ClientMCPGrant) IsEmpty() bool { return len(g.specs) == 0 }

// WithClientMCP mounts client-provided streaming-HTTP MCP servers for the new
// session's lifetime, via a per-session engine (which requires
// Config.SessionEngine, else ErrInvalidArgument).
//
// It takes a ClientMCPGrant, not raw specs: the grant is unforgeable outside this
// package, so "validated and policy-checked" is a type-level fact rather than a
// convention. This option does not validate and must not — one classifier, one
// gate, at the wire seam.
//
// It also arms the ALL-OR-NOTHING mount requirement (clientMCPStrict): every
// requested server must actually connect or the create fails. That is the wire
// contract, and this option is the wire's only entry, so the two travel
// together rather than as a separate flag a handler could forget. The ACP path
// (CreateSessionWithMCP) deliberately does not come through here and keeps
// composition's best-effort behaviour.
//
// An EMPTY grant is a no-op: it arms nothing, so a caller that passes a zero
// value gets the ordinary shared-engine create rather than a strict-mode session
// with nothing to mount.
func WithClientMCP(grant ClientMCPGrant) CreateSessionOption {
	return func(o *createSessionOpts) {
		if grant.IsEmpty() {
			return
		}
		o.clientMCP = append([]MCPServerSpec(nil), grant.specs...)
		o.clientMCPStrict = true
	}
}

func debugMCPNameRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
}

func validateDebugMCPNames(target session.SessionID, names []string) error {
	if len(names) == 0 {
		return nil
	}
	if target == "" {
		return fmt.Errorf("%w: debug MCP servers are legal only with a debug target", ErrInvalidArgument)
	}
	if len(names) > 16 {
		return fmt.Errorf("%w: at most 16 debug MCP servers may be selected", ErrInvalidArgument)
	}
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if len(name) == 0 || len(name) > 64 || strings.Contains(name, "__") {
			return fmt.Errorf("%w: invalid debug MCP server name %q", ErrInvalidArgument, name)
		}
		for _, r := range name {
			if !debugMCPNameRune(r) {
				return fmt.Errorf("%w: invalid debug MCP server name %q", ErrInvalidArgument, name)
			}
		}
		if _, duplicate := seen[name]; duplicate {
			return fmt.Errorf("%w: duplicate debug MCP server %q", ErrInvalidArgument, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// validateAgentDefCreate rejects two agent_definition_name combinations
// (ADR 0353) at the create boundary, before any factory is consulted: a debug
// target (AC1.5 — a named specialist root and the session-debugger admin
// transport are unrelated concepts) and client-supplied MCP servers, wire or
// debug-shaped (AC1.2 — the def's own mcpServers: is the exclusive MCP scope;
// already-configured global servers the def doesn't reference must stay
// unexposed). An empty agent_definition_name is a no-op — the byte-identical
// default path.
func validateAgentDefCreate(opts createSessionOpts) error {
	if opts.agentDefinitionName == "" {
		return nil
	}
	if opts.debugTargetID != "" {
		return fmt.Errorf("%w: agent_definition_name cannot be combined with a debug target", ErrInvalidArgument)
	}
	if len(opts.clientMCP) > 0 || len(opts.debugMCPServers) > 0 {
		return fmt.Errorf("%w: agent_definition_name cannot be combined with client-supplied MCP servers (the def's own mcpServers: is the exclusive MCP scope)", ErrInvalidArgument)
	}
	return nil
}

// WithOwner overrides the owner a CreateSession* call stamps on the new session.
// By DEFAULT the owner comes from the verified principal
// on the context (session.PrincipalFromContext) — a caller can never name its
// own owner in the request body, which is why CreateSessionRequest has no owner
// field. This option is the in-process injection seam for a caller that already
// holds the owning principal out of band: the scheduler fire path, which runs
// under the system principal but must attribute the fire session to the
// SCHEDULE's captured owner.
//
// WithOwner(nil) is the EXPLICIT ownerless injection (a system-owned session
// with nobody to attribute it to) and does NOT fall back to the context
// principal — a fabricated owner is worse than none.
func WithOwner(p *session.Principal) CreateSessionOption {
	return func(o *createSessionOpts) { o.owner, o.ownerSet = p, true }
}

// WithScheduledRelationship is the trusted composition-only creation seam for
// scheduler fires. No public request field maps to this option.
func WithScheduledRelationship(scheduleName string, origin session.SessionID) CreateSessionOption {
	return func(o *createSessionOpts) {
		o.scheduled = &session.SessionRelationship{ScheduleName: scheduleName, OriginSessionID: origin}
	}
}

// errOwnerlessCreate refuses a create that would save a session nobody can reach:
// with ownership enforced, ownsResource admits no caller to an ownerless session.
// It is ErrFailedPrecondition, like the other "verified principal unavailable"
// refusals (attempts, learning), not Unauthenticated: the request reached the
// service, so the host's edge, not the client's credential, is what is missing,
// and a client re-authenticating would not fix it.
var errOwnerlessCreate = fmt.Errorf("%w: ownership enforcement requires a verified caller principal to create a session", ErrFailedPrecondition)

// refuseOwnerlessCreate returns errOwnerlessCreate when ownership is enforced and
// the create has no verified caller. Only an explicit WithOwner(nil) (a
// system-owned session, such as the fire of an ownerless schedule) stays
// ownerless.
func (s *Service) refuseOwnerlessCreate(ctx context.Context, opts createSessionOpts) error {
	if s.cfg.OwnershipEnforced && !opts.ownerSet && session.PrincipalFromContext(ctx) == nil {
		return errOwnerlessCreate
	}
	return nil
}

// resolveOwner picks the owner a create stamps: the explicit WithOwner value
// when the option was passed (nil included — see WithOwner), else the verified
// principal riding the context. An absent principal yields nil — the ownerless
// no-auth path, byte-identical to the pre-ownership behaviour. It NEVER
// fabricates one.
func resolveOwner(ctx context.Context, opts createSessionOpts) *session.Principal {
	if opts.ownerSet {
		return opts.owner
	}
	return session.PrincipalFromContext(ctx)
}

func newCreatedSession(id session.SessionID, mode session.PermissionMode, ref session.EnvironmentRef, limits session.Limits, createdAt time.Time, opts createSessionOpts) (*session.Session, error) {
	var (
		sess *session.Session
		err  error
	)
	switch {
	case opts.debugTargetID != "":
		sess, err = session.NewDebug(id, mode, ref, limits, createdAt, opts.debugTargetID, opts.debugTargetIncarnation)
	case opts.scheduled != nil:
		sess, err = session.NewScheduled(id, mode, ref, limits, createdAt, opts.scheduled.ScheduleName, opts.scheduled.OriginSessionID, opts.scheduled.OriginIncarnation)
	default:
		sess = session.New(id, mode, ref, limits, createdAt)
	}
	if err != nil {
		return nil, err
	}
	// Write-once creation-time label (ADR 0353), stamped here rather than through
	// setSessionLabels/setPerSessionLabels so both create paths (shared-engine
	// fast path and per-session-engine path) get it uniformly without changing
	// those functions' signatures. Empty is the byte-identical default.
	sess.AgentDefinitionName = opts.agentDefinitionName
	return sess, nil
}

// CreateSession allocates a new idle session on the server-owned default placement,
// persists it, and returns it. An unspecified mode falls back to DefaultMode. It
// is the no-selector, no-MCP fast path.
func (s *Service) CreateSession(ctx context.Context, mode session.PermissionMode, limits session.Limits) (*session.Session, error) {
	return s.createSession(ctx, mode, limits, ProviderSelector{}, nil, ProfileDefault, createSessionOpts{})
}

// CreateSessionWithProvider creates a session bound to a non-default
// provider/model selector via a PER-SESSION engine,
// with no client MCP and the DEFAULT profile.
func (s *Service) CreateSessionWithProvider(ctx context.Context, mode session.PermissionMode, limits session.Limits, sel ProviderSelector) (*session.Session, error) {
	return s.CreateSessionWithProfile(ctx, mode, limits, sel, ProfileDefault)
}

// CreateSessionWithProfile creates a session with an optional provider/model
// selector and tool-surface profile. It is the gRPC/HTTP create entrypoint.
// Ordinary sessions use the shared engine unless the selector, profile, broker,
// or learned skills require Config.SessionEngine or Config.SessionEngineWithTools.
// Agent-bound sessions always require Config.AgentDefSessionEngine instead.
// Unknown/unavailable providers surface as ErrInvalidArgument. ModelID without
// ProviderID is rejected for ordinary sessions; agent-bound sessions resolve it
// through the dedicated factory. Placement is server-owned, including authorized
// execution-template selections, no-FS profiles, and trusted supplied bindings.
//
// opts is the variadic options pattern (CreateSessionOption): WithSessionID
// overrides the minted id (the scheduler fire
// path mints a "sched--"-prefixed id). Zero opts mints a fresh id as usual.
func (s *Service) CreateSessionWithProfile(ctx context.Context, mode session.PermissionMode, limits session.Limits, sel ProviderSelector, profile SessionProfile, opts ...CreateSessionOption) (*session.Session, error) {
	var o createSessionOpts
	for _, opt := range opts {
		opt(&o)
	}
	if err := s.bindScheduledOrigin(ctx, &o); err != nil {
		return nil, err
	}
	// A model-only selector is valid for agent-bound sessions: their dedicated
	// factory resolves the provider from the definition.
	if sel.ProviderID == "" && sel.ModelID != "" && o.agentDefinitionName == "" {
		return nil, fmt.Errorf("%w: model_id requires provider_id (a bare model on the default provider is ambiguous)", ErrInvalidArgument)
	}
	return s.createSessionWithOptions(ctx, mode, limits, sel, profile, o)
}

func (s *Service) createSessionWithOptions(ctx context.Context, mode session.PermissionMode, limits session.Limits, sel ProviderSelector, profile SessionProfile, opts createSessionOpts) (*session.Session, error) {
	if err := validateDebugMCPNames(opts.debugTargetID, opts.debugMCPServers); err != nil {
		return nil, err
	}
	if err := validateAgentDefCreate(opts); err != nil {
		return nil, err
	}
	return s.createSession(ctx, mode, limits, sel, opts.clientMCP, profile, opts)
}

// createSession is the single create path generalizing the shared-engine fast
// path, the per-session provider/model selector, the per-session client MCP
// servers, and the session profile. A session needs a PER-SESSION engine when
// the selector is non-zero OR specs are non-empty OR the profile is no-fs (the
// shared engine has the FS tools baked in — a no-FS session MUST NOT ride it);
// otherwise it uses the shared engine (zero overhead, no registry entry —
// today's byte-identical path). The factory takes all three inputs so a session
// combining them gets ONE engine over ONE catalog. On a persist failure after
// the engine was built, the per-session MCP manager is torn down so a failed
// create never leaks it.
//
// The placement binder returns the complete environment for either the
// server-owned default or explicit no-FS attenuation. A no-FS session registers
// that complete environment as its per-session OVERRIDE at create time (the
// ACP-buffer-workspace mechanism, under the same lock as engine registration),
// so run entry never constructs a filesystem workspace for it.
// setSessionLabels records the neutral provider+model selector and the
// tool-surface profile onto the freshly-created aggregate as write-once creation
// labels. The aggregate stores them opaquely (it never interprets the
// ProviderSelector type, which stays a server-adapter type); persisting them is
// what lets rehydrateSession rebuild the SAME engine after a restart. For the
// empty-selector default profile this writes the zero values, so a default
// session's snapshot carries no selector/profile labels (the labels omitempty
// out of the JSON).
type carriedAuthority struct {
	authority         session.Authority
	bound             bool
	brokerKeys        []string
	brokerKeysPresent bool
}

func setSessionLabels(sess *session.Session, sel ProviderSelector, profile SessionProfile, owner *session.Principal, authority session.Authority, brokerKeys []string, brokerKeysPresent bool) error {
	sess.Profile = string(profile)
	sess.ProviderID = sel.ProviderID
	sess.ModelID = sel.ModelID
	sess.ReasoningEffort = sel.ReasoningEffort
	// Owner and authority are independently stamped at the same root seam.
	if err := sess.RestoreLabels(owner, authority); err != nil {
		return err
	}
	return sess.RestoreWorkspaceEnrollmentBrokerKeys(brokerKeys, brokerKeysPresent)
}

// reasoningEffortAuto is the explicit "provider default, ignore the operator
// default" reasoning-effort selector token.
const reasoningEffortAuto = "auto"

// storedProviderSelector rebuilds the construction selector from a session's
// persisted labels. An agent-bound session's labels hold its REQUESTED reasoning
// effort, where an explicit "auto" is stored as "" (see
// SessionEngineResult.RequestedReasoningEffort). Feeding that "" back as a selector would
// instead mean "inherit the operator default", so an agent-bound session's empty
// effort is reconstructed as explicit "auto". Unbound sessions keep their
// existing semantics.
func storedProviderSelector(sess *session.Session) ProviderSelector {
	sel := ProviderSelector{ProviderID: sess.ProviderID, ModelID: sess.ModelID, ReasoningEffort: sess.ReasoningEffort}
	if sess.AgentDefinitionName != "" && sel.ReasoningEffort == "" {
		sel.ReasoningEffort = reasoningEffortAuto
	}
	return sel
}

func (s *Service) setTitleGenerationEligibility(sess *session.Session, sel ProviderSelector) {
	if s.cfg.TitleGenerationEligible != nil && s.cfg.TitleGenerationEligible(sel) {
		sess.SetTitleGeneration(session.TitleGenerationPending)
	}
}

func (s *Service) setPerSessionLabels(sess *session.Session, sel ProviderSelector, profile SessionProfile, owner *session.Principal, opts createSessionOpts, res SessionEngineResult, carried carriedAuthority) error {
	if opts.agentDefinitionName != "" {
		// An agent-bound session's Authority is minted DIRECTLY from the def's
		// own resolved catalog + resource-capability list by
		// AgentDefSessionEngine (ADR 0353, AC1.9) — never
		// Config.RootAuthority's deployment-default closure, and never widened
		// afterwards: client MCP never reaches an agent-bound session's create
		// path (AC1.10), and the only broker tools it gets are the gateway tools
		// its definition's MCP tool limit allows, already in that catalog when
		// the authority is minted (#2938). It mounts no broker bundle, so a
		// fresh session records empty (present) enrollment provenance like any
		// root without one.
		brokerKeys, brokerKeysPresent := carried.brokerKeys, carried.brokerKeysPresent
		if !carried.bound {
			brokerKeys, brokerKeysPresent = res.BrokerRegistrationKeys, true
		}
		sel = ProviderSelector{ProviderID: res.ProviderID, ModelID: res.ModelID, ReasoningEffort: res.RequestedReasoningEffort}
		return setSessionLabels(sess, sel, profile, owner, res.Authority, brokerKeys, brokerKeysPresent)
	}
	authority := s.rootAuthority(sess.Kind, carried)
	brokerKeys, brokerKeysPresent := carried.brokerKeys, carried.brokerKeysPresent
	// Broker wrappers and client-mounted MCP tools are both resolved only after
	// the process root authority was minted (they are per-SESSION, not known at
	// build time). Include this session's exact set in a fresh root without
	// widening authority carried from another session.
	if !carried.bound {
		brokerKeys, brokerKeysPresent = res.BrokerRegistrationKeys, true
		if len(res.BrokerRegistrationKeys) != 0 || len(res.MountedClientMCPTools) != 0 {
			seen := make(map[string]struct{}, len(authority.CapabilitySet.Tools)+len(res.BrokerRegistrationKeys)+len(res.MountedClientMCPTools))
			for _, name := range authority.CapabilitySet.Tools {
				seen[name] = struct{}{}
			}
			for _, name := range res.BrokerRegistrationKeys {
				if _, ok := seen[name]; ok {
					continue
				}
				seen[name] = struct{}{}
				authority.CapabilitySet.Tools = append(authority.CapabilitySet.Tools, name)
			}
			for _, name := range res.MountedClientMCPTools {
				if _, ok := seen[name]; ok {
					continue
				}
				seen[name] = struct{}{}
				authority.CapabilitySet.Tools = append(authority.CapabilitySet.Tools, name)
			}
			sort.Strings(authority.CapabilitySet.Tools)
		}
	}
	if sess.Kind == session.SessionKindDebug {
		authority.CapabilitySet.Tools = append(authority.CapabilitySet.Tools, res.DebugMCPTools...)
		sess.DebugMCPServers = append([]string(nil), opts.debugMCPServers...)
		sess.DebugMCPTools = append([]string(nil), res.DebugMCPTools...)
	}
	return setSessionLabels(sess, sel, profile, owner, authority, brokerKeys, brokerKeysPresent)
}

func (s *Service) rootAuthority(kind session.SessionKind, carried carriedAuthority) session.Authority {
	if carried.bound {
		return carried.authority
	}
	if s.cfg.RootAuthority == nil {
		return session.Authority{}
	}
	return s.cfg.RootAuthority(kind)
}

// seedCarryover seeds the freshly-created (idle) session with an optional
// carryover snapshot (issue #20). A nil snapshot is a no-op (the byte-identical
// no-carryover default); a non-nil snapshot is seeded via session.SeedHistory,
// which re-validates tool-pairing (ForkSnapshot already stripped trailing
// orphans, so this is a defense-in-depth re-check) and is legal only from
// StateIdle (a freshly-created session). The error is wrapped for the caller to
// map to a status; on failure the caller tears down any per-session engine it
// already built.
func seedCarryover(sess *session.Session, snap []session.Message) error {
	if snap == nil {
		return nil
	}
	if err := sess.SeedHistory(snap); err != nil {
		return fmt.Errorf("server: seed carryover history: %w", err)
	}
	return nil
}

// createRequest is the immutable caller-controlled shape a retried explicit ID
// must match. It deliberately excludes the owner: that comes only from the
// verified context and is checked separately.
type createRequest struct {
	environmentRef      session.EnvironmentRef
	mode                session.PermissionMode
	limits              session.Limits
	selector            ProviderSelector
	profile             SessionProfile
	execution           ExecutionSelection
	sourceID            session.SessionID
	kind                session.SessionKind
	relationship        session.SessionRelationship
	agentDefinitionName string
}

func newCreateRequest(ref session.EnvironmentRef, mode session.PermissionMode, limits session.Limits, selector ProviderSelector, profile SessionProfile, sourceID session.SessionID, opts createSessionOpts) createRequest {
	request := createRequest{environmentRef: ref, mode: mode, limits: limits, selector: selector, profile: profile, execution: opts.execution, sourceID: sourceID, kind: session.SessionKindMain, agentDefinitionName: opts.agentDefinitionName}
	switch {
	case opts.debugTargetID != "":
		request.kind = session.SessionKindDebug
		request.relationship = session.SessionRelationship{DebugTargetID: opts.debugTargetID, DebugTargetIncarnation: opts.debugTargetIncarnation}
	case opts.scheduled != nil:
		request.kind = session.SessionKindScheduled
		request.relationship = *opts.scheduled
	}
	return request
}

// agentIntentFingerprint covers the request values that factory resolution can
// clamp or replace. Other immutable labels are compared directly in matches.
// %q preserves opaque selector bytes; the version fixes the field order/encoding.
func (r createRequest) agentIntentFingerprint() string {
	intent := fmt.Sprintf("%q:%d:%d:%d:%q:%q:%q:%q", r.mode,
		r.limits.MaxTurns, r.limits.MaxToolCalls, r.limits.MaxConsecutiveFailures,
		r.selector.ProviderID, r.selector.ModelID, r.selector.ReasoningEffort, r.agentDefinitionName)
	digest := sha256.Sum256([]byte(intent))
	return "v1:" + hex.EncodeToString(digest[:])
}

func (r createRequest) matches(sess *session.Session) bool {
	if r.sourceID != "" || sess.EnvironmentRef != r.environmentRef ||
		sess.Profile != string(r.profile) ||
		sess.Kind != r.kind || sess.Relationship != r.relationship ||
		sess.ExecutionTemplateID != r.execution.ID || sess.ExecutionTemplateRevision != r.execution.Revision ||
		sess.AgentDefinitionName != r.agentDefinitionName {
		return false
	}
	effective := executionSessionCapabilities(sess)
	for _, name := range r.execution.Capabilities {
		if !slices.Contains(effective, name) {
			return false
		}
	}
	if r.agentDefinitionName != "" {
		// Legacy effective values cannot prove original intent. Refuse rather
		// than re-resolving a possibly changed definition or guessing equality.
		return sess.AgentCreateIntent != "" && sess.AgentCreateIntent == r.agentIntentFingerprint()
	}
	return sess.Mode == r.mode && sess.Limits == r.limits &&
		sess.ProviderID == r.selector.ProviderID && sess.ModelID == r.selector.ModelID &&
		sess.ReasoningEffort == r.selector.ReasoningEffort
}

func sameCreateOwner(a, b *session.Principal) bool {
	return (a == nil && b == nil) || a.SameIdentity(b)
}

func (s *Service) classifyCreateWinner(existing *session.Session, owner *session.Principal, request createRequest) (*session.Session, error) {
	if !s.cfg.OwnershipEnforced {
		return nil, fmt.Errorf("%w: session id %q already exists", ErrInvalidArgument, existing.ID)
	}
	if !sameCreateOwner(existing.Owner, owner) {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, existing.ID)
	}
	if !request.matches(existing) {
		return nil, fmt.Errorf("%w: session id %q was retried with a different request", ErrInvalidArgument, existing.ID)
	}
	return existing, nil
}

func (s *Service) classifyExistingCreateRetry(ctx context.Context, existing *session.Session, owner *session.Principal, mode session.PermissionMode, limits session.Limits, sel ProviderSelector, profile SessionProfile, opts createSessionOpts) (*session.Session, error) {
	request := newCreateRequest(existing.EnvironmentRef, mode, limits, sel, profile, opts.sourceSessionID, opts)
	winner, err := s.classifyCreateWinner(existing, owner, request)
	if err != nil {
		return nil, err
	}
	binding, err := s.placementBinder.Reattach(ctx, PlacementReattachRequest{
		Ref: existing.EnvironmentRef, Principal: owner, Scope: s.cfg.PlacementScope, BindingID: existing.ID,
	})
	if err != nil {
		s.logPlacementProviderError(ctx, "reattach explicit session retry", err)
		return nil, err
	}
	if binding.Close != nil {
		defer func() { _ = binding.Close() }()
	}
	workspace := binding.Environment.Workspace().Root()
	if profile == ProfileNoFS && workspace != "" || profile != ProfileNoFS && workspace == "" {
		return nil, ErrInvalidPlacementBinding
	}
	return winner, nil
}

func (s *Service) reserveCreateID(ctx context.Context, id session.SessionID, owner *session.Principal) (*session.Session, func(), error) {
	s.mu.Lock()
	_, liveEngine := s.sessionEngines[id]
	_, reserved := s.reservedIDs[id]
	if liveEngine || reserved {
		s.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: session id %q is already in use", ErrInvalidArgument, id)
	}
	s.reservedIDs[id] = struct{}{}
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		delete(s.reservedIDs, id)
		s.mu.Unlock()
	}
	existing, err := s.cfg.Store.Load(ctx, id)
	if errors.Is(err, port.ErrSessionNotFound) {
		return nil, release, nil
	}
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("%w: placement storage failed", ErrInternal)
	}
	sameOwner := existing != nil && (existing.Owner == nil && owner == nil || existing.Owner.SameIdentity(owner))
	if !sameOwner {
		release()
		return nil, nil, foreignCreateIDError(id)
	}
	return existing, release, nil
}

// foreignCreateIDError is the error a create naming an explicit ID gets when
// another owner holds that ID: not found, so the create learns nothing about
// the other owner. It is the same whether a saved session or only an identity
// broker session holds the ID, so the two cannot be told apart.
func foreignCreateIDError(id session.SessionID) error {
	return fmt.Errorf("%w: %q", ErrNotFound, id)
}

func (s *Service) reserveGeneratedSessionID(ctx context.Context, id session.SessionID) (func(), error) {
	s.mu.Lock()
	_, liveEngine := s.sessionEngines[id]
	_, reserved := s.reservedIDs[id]
	if liveEngine || reserved {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: session id %q is already in use", ErrInvalidArgument, id)
	}
	s.reservedIDs[id] = struct{}{}
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		delete(s.reservedIDs, id)
		s.mu.Unlock()
	}
	if existing, err := s.cfg.Store.Load(ctx, id); err == nil && existing != nil {
		release()
		return nil, fmt.Errorf("%w: generated session id %q already exists: %w", ErrInvalidArgument, id, port.ErrSessionAlreadyExists)
	} else if err != nil && !errors.Is(err, port.ErrSessionNotFound) {
		release()
		s.logDiscoveryError(ctx, "probe generated session placement", err)
		return nil, fmt.Errorf("%w: placement storage failed", ErrInternal)
	}
	return release, nil
}

func (s *Service) persistNewSession(ctx context.Context, sess *session.Session) error {
	if port.SupportsSessionCreate(s.cfg.Store) {
		creator := s.cfg.Store.(port.SessionCreator)
		return creator.Create(ctx, sess)
	}
	if s.cfg.OwnershipEnforced {
		return fmt.Errorf("%w: ownership enforcement requires a session store with atomic create capability", ErrConfig)
	}
	return s.saveSession(ctx, sess)
}

func (s *Service) persistCreatedSession(ctx context.Context, sess *session.Session, owner *session.Principal, request *createRequest) (*session.Session, error) {
	// Open the identity broker session before saving, converting the request's
	// access token: a refused token then fails the create before it saved
	// anything, so the client's retry cannot leave a second session behind.
	// Callers roll back the placement and engine of an unsaved session.
	preOpened, err := s.preOpenIdentityBrokerSession(ctx, sess)
	if err != nil {
		return nil, err
	}
	persistDone := creatediag.Begin(ctx, "session_persist")
	persistErr := s.persistNewSession(ctx, sess)
	persistDone(persistErr)
	if err := persistErr; err != nil {
		// Not saved, or saved by a concurrent create that won: the broker
		// session opened above is this attempt's alone, so close it by ID.
		s.closePreOpenedBrokerSession(ctx, string(sess.ID), preOpened)
		if existing, ok, collisionErr := s.resolveCreateCollision(ctx, sess.ID, owner, request, err); ok || collisionErr != nil {
			return existing, collisionErr
		}
		if errors.Is(err, port.ErrSessionAlreadyExists) {
			return nil, fmt.Errorf("%w", port.ErrSessionAlreadyExists)
		}
		if errors.Is(err, ErrConfig) {
			return nil, err
		}
		s.logDiscoveryError(ctx, "persist session placement", err)
		return nil, fmt.Errorf("%w: placement storage failed", ErrInternal)
	}
	if sess.TitleGeneration != session.TitleGenerationDisabled {
		s.publishTitle(context.WithoutCancel(ctx), sess)
	}
	return sess, nil
}

func (s *Service) resolveCreateCollision(ctx context.Context, id session.SessionID, owner *session.Principal, request *createRequest, createErr error) (*session.Session, bool, error) {
	if !errors.Is(createErr, port.ErrSessionAlreadyExists) || request == nil {
		return nil, false, nil
	}
	existing, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		s.logDiscoveryError(ctx, "load session placement collision", err)
		return nil, false, fmt.Errorf("%w: placement storage failed", ErrInternal)
	}
	winner, err := s.classifyCreateWinner(existing, owner, *request)
	return winner, err == nil, err
}

func (s *Service) authorizeDebugTarget(ctx context.Context, id session.SessionID) error {
	target, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			return fmt.Errorf("%w", ErrNotFound)
		}
		return fmt.Errorf("server: load debug target: %w", err)
	}
	if target == nil || target.ID != id || s.authorizeSession(ctx, target) != nil {
		return fmt.Errorf("%w", ErrNotFound)
	}
	return nil
}

func (s *Service) validateDebugCreate(ctx context.Context, profile SessionProfile, specs []MCPServerSpec, opts createSessionOpts) error {
	if opts.debugTargetID == "" {
		return nil
	}
	if profile != ProfileNoFS {
		return fmt.Errorf("%w: debug sessions require profile %q", ErrInvalidArgument, ProfileNoFS)
	}
	if opts.sourceSessionID != "" || opts.scheduled != nil || len(specs) > 0 {
		return fmt.Errorf("%w: debug target cannot be combined with source, scheduled, or client MCP relationships", ErrInvalidArgument)
	}
	if opts.idSet && opts.id == opts.debugTargetID {
		return fmt.Errorf("%w: debug session must be separate from its target", ErrInvalidArgument)
	}
	return s.authorizeDebugTarget(ctx, opts.debugTargetID)
}

// bindScheduledOrigin binds a fire to its origin's incarnation and agent
// definition; the definition's factory refuses a name that no longer resolves.
func (s *Service) bindScheduledOrigin(ctx context.Context, opts *createSessionOpts) error {
	if opts.scheduled == nil || opts.scheduled.OriginSessionID == "" {
		return nil
	}
	origin, err := s.cfg.Store.Load(ctx, opts.scheduled.OriginSessionID)
	if err != nil || origin == nil {
		return errScheduledOriginUnavailable
	}
	name := origin.AgentDefinitionName
	if opts.agentDefinitionName != "" && opts.agentDefinitionName != name {
		return fmt.Errorf("%w: a fire uses its origin's agent definition", ErrInvalidArgument)
	}
	opts.agentDefinitionName = name
	opts.scheduled.OriginIncarnation = origin.Incarnation()
	return nil
}

var errScheduledOriginUnavailable = fmt.Errorf("%w: scheduled origin is unavailable", ErrNotFound)

func (s *Service) bindRelatedIncarnations(ctx context.Context, opts *createSessionOpts) error {
	if opts.scheduled != nil && opts.scheduled.OriginSessionID != "" {
		origin, err := s.cfg.Store.Load(ctx, opts.scheduled.OriginSessionID)
		if err != nil || origin == nil || origin.Incarnation() != opts.scheduled.OriginIncarnation {
			return errScheduledOriginUnavailable
		}
	}
	if opts.debugTargetID != "" {
		target, err := s.cfg.Store.Load(ctx, opts.debugTargetID)
		if err != nil || target == nil || s.authorizeSession(ctx, target) != nil {
			return fmt.Errorf("%w: debug target is unavailable", ErrNotFound)
		}
		opts.debugTargetIncarnation = target.Incarnation()
	}
	return nil
}

// createSession creates and saves a session, then registers its main agent in
// its identity broker session. A request that carries an access token already
// opened the broker session before the save (persistCreatedSession), and that
// open's refusal fails the create. The open and registration after the save
// use the saved session, so a create that lost a race opens with the winner's
// incarnation. Their failure does not fail the create: the session is already
// saved, so returning an error would make the client's retry create a second
// one; the open is retried before each run, which refuses to start the agent
// without a broker session. Like fork and clear, it is best effort: it
// outlives the caller's cancellation, so a saved session is not left
// unregistered by a client that went away, and is bounded, so a slow broker
// cannot hold the session's runEntryMu.
func (s *Service) createSession(ctx context.Context, mode session.PermissionMode, limits session.Limits, sel ProviderSelector, specs []MCPServerSpec, profile SessionProfile, opts createSessionOpts) (*session.Session, error) {
	sess, err := s.createSessionRecord(ctx, mode, limits, sel, specs, profile, opts)
	if err == nil && sess != nil {
		openCtx, cancelOpen := context.WithTimeout(context.WithoutCancel(ctx), engineCloseTimeout)
		_ = s.openSavedIdentityBrokerSession(openCtx, sess.ID) // logged; retried at run entry
		cancelOpen()
	}
	return sess, err
}

//nolint:gocyclo // Creation intentionally keeps placement, ownership, limits, engine selection, and persistence in one transaction.
func (s *Service) createSessionRecord(ctx context.Context, mode session.PermissionMode, limits session.Limits, sel ProviderSelector, specs []MCPServerSpec, profile SessionProfile, opts createSessionOpts) (*session.Session, error) {
	if profile != ProfileDefault && profile != ProfileNoFS {
		return nil, fmt.Errorf("%w: unknown session profile %q", ErrInvalidArgument, profile)
	}
	placementSelector, selectedProfile, selectionErr := opts.execution.placement()
	if selectionErr != nil {
		return nil, selectionErr
	}
	requested, capabilityErr := opts.execution.requestedCapabilities()
	if capabilityErr != nil {
		return nil, capabilityErr
	}
	if err := s.refuseCapabilityRequest(requested, placementSelector, opts); err != nil {
		return nil, err
	}
	opts.capabilities = requested
	if opts.execution.Kind != "" {
		if profile != ProfileDefault && profile != selectedProfile {
			return nil, ErrInvalidArgument
		}
		profile = selectedProfile
	}
	if placementSelector.IsTemplate() && (!s.cfg.OwnershipEnforced || session.PrincipalFromContext(ctx) == nil || opts.ownerSet && !sameCreateOwner(opts.owner, session.PrincipalFromContext(ctx)) || opts.sourceSessionID != "" || opts.placement != nil) {
		return nil, ErrInvalidPlacementSelection
	}
	if err := s.validateDebugCreate(ctx, profile, specs, opts); err != nil {
		return nil, err
	}
	if opts.sourceSessionID != "" && opts.placement == nil {
		selectedSource, sourceErr := s.GetSession(ctx, opts.sourceSessionID)
		if sourceErr != nil {
			return nil, sourceErr
		}
		if selectedSource.ExecutionTemplateRevision != "" || selectedSource.EnvironmentRef.Kind == session.EnvironmentKind("kubernetes") {
			return nil, fmt.Errorf("%w: remote carryover requires an exact source placement", ErrInvalidPlacementSelection)
		}
	}
	if placementSelector.IsTemplate() {
		if !s.executionCatalogAvailable() {
			return nil, ErrExecutionTemplatesDisabled
		}
		if !s.cfg.ExecutionTemplateAllowed(session.PrincipalFromContext(ctx), opts.execution.ID, opts.execution.Revision) {
			return nil, ErrPlacementNotFound
		}
	}
	definitelyPerSession := s.cfg.MCPBroker != nil || sel.ProviderID != "" || sel.ModelID != "" || sel.ReasoningEffort != "" || len(specs) != 0 || profile == ProfileNoFS || s.cfg.LearnedSkills != nil
	if definitelyPerSession {
		switch {
		case opts.agentDefinitionName != "":
			if s.cfg.AgentDefSessionEngine == nil {
				return nil, fmt.Errorf("%w: session-scoped agent identity is not supported (no agent-def session-engine factory configured)", ErrInvalidArgument)
			}
		case opts.debugTargetID != "":
			if s.cfg.DebugSessionEngine == nil {
				return nil, fmt.Errorf("%w: session debugging is not supported", ErrInvalidArgument)
			}
		default:
			if s.cfg.SessionEngine == nil && s.cfg.SessionEngineWithTools == nil {
				return nil, fmt.Errorf("%w: per-session engine not supported (no session-engine factory configured)", ErrInvalidArgument)
			}
		}
		if s.sessionEnginesFull() {
			return nil, fmt.Errorf("%w: %d", ErrTooManySessionEngines, s.cfg.MaxSessionEngines)
		}
	}
	var (
		err       error
		workspace string
	)
	if mode == "" {
		mode = s.cfg.DefaultMode
	}
	if err := s.admitMode(mode); err != nil {
		return nil, err
	}
	// Fill any UNSET (zero) limit field from the injected defaults, per-field. An
	// all-zero Limits inherits every default (so a default session cannot run
	// unbounded); a Limits that pins only some caps keeps those and inherits the
	// rest, rather than the old all-or-nothing substitution that silently disabled
	// the unset caps. A zero field means "unset", not "explicitly unlimited".
	//
	// Skipped for an agent-bound create (ADR 0353, AC1.12): the bound def's OWN
	// configured Limits substitute for the deployment default there, and the
	// AgentDefSessionEngine factory alone can tell "zero means not supplied" apart
	// from "already filled in" — folding cfg.DefaultLimits in here first would
	// destroy that signal before the factory ever sees it. createPerSessionEngine
	// applies the factory-returned, already-tightened SessionEngineResult.Limits
	// in its place.
	if opts.agentDefinitionName == "" {
		limits = limits.WithDefaults(s.cfg.DefaultLimits)
	}

	// The owner stamped on the new session: the explicit WithOwner injection, else
	// the verified principal on the context, else nil (the ownerless no-auth path).
	owner := resolveOwner(ctx, opts)
	// Every entry point (gRPC, HTTP, ACP, in-process) goes through this refusal
	// before this path binds or saves anything. A binding the caller already made
	// (WithPlacementBinding) is rolled back here, because the rollback deferred
	// below is not registered yet.
	if err := s.refuseOwnerlessCreate(ctx, opts); err != nil {
		rollbackUnpublishedPlacement(s, opts.placement)
		return nil, err
	}
	// Durable placement allocation is keyed by the final session id. Mint it once
	// before Bind; the id is never replaced after a remote allocation succeeds.
	finalID := opts.id
	generatedID := !opts.idSet
	if opts.idSet && finalID == "" {
		return nil, fmt.Errorf("%w: session id must not be empty", ErrInvalidArgument)
	}
	if !opts.idSet {
		finalID = s.cfg.NewID()
	}
	if s.cfg.MCPBroker != nil && !brokercontract.ValidLogicalSessionID(finalID) {
		return nil, fmt.Errorf("%w: session id is not admissible for broker", ErrInvalidArgument)
	}
	creatediag.Session(ctx, string(finalID))
	probeDone := creatediag.Begin(ctx, "session_id_probe")
	var existingCreate *session.Session
	var releaseCreate func()
	if generatedID {
		releaseCreate, err = s.reserveGeneratedSessionID(ctx, finalID)
	} else {
		existingCreate, releaseCreate, err = s.reserveCreateID(ctx, finalID, owner)
	}
	probeDone(err)
	if err != nil {
		return nil, err
	}
	defer releaseCreate()
	if existingCreate != nil {
		if opts.placement != nil {
			if opts.placement.Close != nil {
				defer func() { _ = opts.placement.Close() }()
			}
			if err := validatePlacementBinding(*opts.placement); err != nil {
				return nil, err
			}
			if opts.placement.Ref != existingCreate.EnvironmentRef {
				return nil, ErrInvalidPlacementBinding
			}
			workspace := opts.placement.Environment.Workspace().Root()
			if profile == ProfileNoFS && workspace != "" || profile != ProfileNoFS && workspace == "" {
				return nil, ErrInvalidPlacementBinding
			}
		}
		if err := s.bindRelatedIncarnations(ctx, &opts); err != nil {
			return nil, err
		}
		return s.classifyExistingCreateRetry(ctx, existingCreate, owner, mode, limits, sel, profile, opts)
	}
	var placement *PlacementBinding
	if opts.placement != nil {
		if err := validatePlacementBinding(*opts.placement); err != nil {
			return nil, err
		}
		placement = opts.placement
		executionRoot := placement.Environment.Workspace().Root()
		workspace, err = PlacementGovernanceRoot(*placement)
		if err != nil {
			return nil, err
		}
		if profile == ProfileNoFS && executionRoot != "" || profile != ProfileNoFS && executionRoot == "" {
			return nil, ErrInvalidPlacementBinding
		}
	} else {
		selectorForBind := placementSelector
		if profile == ProfileNoFS {
			selectorForBind = NoFSPlacement()
		}
		workspace, placement, err = s.bindPlacementForCreate(
			ctx,
			selectorForBind,
			profile,
			owner,
			finalID,
			opts.capabilities,
		)
		if err != nil {
			return nil, err
		}
		if placement != nil && placement.Ref.Kind == session.EnvKindNoFS {
			profile = ProfileNoFS
		}
	}
	publishedPlacement := false
	defer func() {
		if !publishedPlacement {
			rollbackUnpublishedPlacement(s, placement)
		}
	}()
	if err := s.bindRelatedIncarnations(ctx, &opts); err != nil {
		return nil, err
	}

	// Reserve the final id for the rest of creation. Placement allocation above is
	// idempotent on this same key, so a retry cannot allocate a second environment.
	request := newCreateRequest(placement.Ref, mode, limits, sel, profile, opts.sourceSessionID, opts)
	var retryRequest *createRequest
	if !generatedID || s.cfg.MCPBroker != nil || s.cfg.SessionContextEngine != nil {
		retryRequest = &request
	}
	mintID := func() session.SessionID { return finalID }

	// Issue #20 (model-switch context carryover): when a source session is
	// named, validate it (turn-boundary) and snapshot its conversation ONCE
	// here, so both create branches seed the new session's history BEFORE the
	// first Store.Save (the persisted snapshot records the seeded history). The
	// snapshot is a deep copy (session.ForkSnapshot) with trailing unanswered
	// tool calls stripped, so it is tool-pairing-valid for SeedHistory. An empty
	// sourceSessionID (the default) skips carryover entirely — byte-identical to
	// the pre-issue-#20 path. The new session's resolved provider is
	// sel.ProviderID (empty => server default, resolved against
	// DefaultResolvedModel inside validateCarryover); a SAME-provider carryover
	// replays the history verbatim, a CROSS-provider carryover strips the
	// provider-private blobs (session.StripProviderState).
	// A carryover fork replaces the context owner with the source's owner below.

	var carrySnap []session.Message
	var carried carriedAuthority
	if opts.sourceSessionID != "" {
		snap, srcOwner, sourceCarried, err := s.validateCarryover(ctx, opts.sourceSessionID, sel.ProviderID)
		if err != nil {
			return nil, err
		}
		carrySnap = snap
		carried = sourceCarried
		// A fork inherits the SOURCE's owner, overriding the context principal
		// (and any WithOwner) — see validateCarryover.
		owner = srcOwner
	}

	needPerSession := s.cfg.MCPBroker != nil ||
		s.sessionNeedsPerFactory(sel, specs, profile, workspace) ||
		s.cfg.LearnedSkills != nil ||
		opts.agentDefinitionName != "" ||
		s.sharedEngineExceeds(placement.AdmittedCapabilities)
	if !needPerSession {
		// Workspace broker wrappers only enter per-session catalogues; the shared
		// engine can therefore identify a conflicting non-broker registration by
		// exact catalog membership without forcing this create onto a factory.
		if carried.brokerKeysPresent {
			sharedRegistrationKeys := make([]string, 0, len(carried.brokerKeys))
			for _, key := range carried.brokerKeys {
				if s.cfg.Engine.HasTool(key) {
					sharedRegistrationKeys = append(sharedRegistrationKeys, key)
				}
			}
			if key, overlaps := workspaceEnrollmentRegistrationOverlap(carried.brokerKeys, carried.authority.CapabilitySet.Tools, sharedRegistrationKeys); overlaps {
				return nil, &WorkspaceEnrollmentCollisionError{Key: key}
			}
		}
		// Shared-engine fast path. The labels are
		// the empty pair + default profile here (the empty-selector default profile is
		// exactly the no-per-session case), so setLabels persists nothing new — the
		// snapshot carries no selector/profile labels.
		sess, err := newCreatedSession(mintID(), mode, placement.Ref, limits, s.cfg.Now(), opts)
		if err != nil {
			return nil, fmt.Errorf("server: create session metadata: %w", err)
		}
		brokerKeysPresent := true
		if carried.bound {
			brokerKeysPresent = carried.brokerKeysPresent
		}
		if err := setSessionLabels(sess, sel, profile, owner, s.rootAuthority(sess.Kind, carried), carried.brokerKeys, brokerKeysPresent); err != nil {
			return nil, err
		}
		if opts.execution.Kind == PlacementSelectorTemplate {
			sess.ExecutionTemplateID, sess.ExecutionTemplateRevision = opts.execution.ID, opts.execution.Revision
		}
		s.setTitleGenerationEligibility(sess, sel)
		stampExecutionCapabilities(
			sess,
			s.cfg.Engine,
			placement.Environment,
			placement.AdmittedCapabilities,
		)
		if err := checkEffectiveCapabilities(opts.capabilities, sess); err != nil {
			return nil, err
		}
		if err := seedCarryover(sess, carrySnap); err != nil {
			return nil, err
		}
		created, err := s.persistPlacedCreatedSession(ctx, sess, owner, retryRequest, placement)
		if created == sess {
			// A lost reference-commit response does not unpublish the session.
			s.installSessionPlacement(sess.ID, *placement, opts.placementEnvironmentOverride)
			publishedPlacement = true
		}
		return created, err
	}

	return s.createPerSessionEngine(ctx, mintID, mode, workspace, limits, sel, specs, profile, carrySnap, owner, opts, carried, retryRequest, placement, &publishedPlacement)
}

// createPerSessionEngine is the per-session-engine create branch, factored out
// of createSession so createSession stays under the gocyclo threshold. It
// enforces the engine-factory + registry-cap discipline (cheap pre-check, build
// outside the lock, authoritative re-check + register under the lock), seeds any
// carryover history BEFORE the first Store.Save, and on a persist failure
// evicts the reservation and tears the freshly-built engine down so a failed
// create leaks neither a slot nor a connection. See createSession for the
// profile-aware workspace rule and the carryover snapshot semantics.
//
//nolint:gocyclo // Creation keeps factory, authorization, broker ownership, registration, and teardown in one transaction.
func (s *Service) createPerSessionEngine(ctx context.Context, mintID func() session.SessionID, mode session.PermissionMode, workspace string, limits session.Limits, sel ProviderSelector, specs []MCPServerSpec, profile SessionProfile, carrySnap []session.Message, owner *session.Principal, opts createSessionOpts, carried carriedAuthority, retryRequest *createRequest, placement *PlacementBinding, publishedPlacement *bool) (*session.Session, error) {
	ctx = withExecutionCapabilities(ctx, placement.AdmittedCapabilities)
	switch {
	case opts.agentDefinitionName != "":
		if s.cfg.AgentDefSessionEngine == nil {
			return nil, fmt.Errorf("%w: session-scoped agent identity is not supported (no agent-def session-engine factory configured)", ErrInvalidArgument)
		}
	case opts.debugTargetID != "":
		if s.cfg.DebugSessionEngine == nil {
			return nil, fmt.Errorf("%w: session debugging is not supported", ErrInvalidArgument)
		}
	default:
		if s.cfg.SessionEngine == nil && s.cfg.SessionEngineWithTools == nil {
			return nil, fmt.Errorf("%w: per-session engine not supported (no session-engine factory configured)", ErrInvalidArgument)
		}
	}
	// Cheap cap pre-check (CWE-770): reject BEFORE the factory connects MCP /
	// allocates an engine when the registry is already full, so a hostile client
	// that never releases its sessions cannot even drive the (more expensive) build
	// path. The authoritative re-check under lock at registration below closes the
	// TOCTOU window (two concurrent creates racing the last slot).
	if s.sessionEnginesFull() {
		return nil, fmt.Errorf("%w: %d", ErrTooManySessionEngines, s.cfg.MaxSessionEngines)
	}

	var res SessionEngineResult
	var err error
	var debugTarget *session.Session
	var broker *localBrokerAttachment
	var committed bool
	var id session.SessionID
	if s.cfg.SessionContextEngine != nil && opts.debugTargetID == "" {
		id = mintID()
		unlock := s.runEntryMu.lock(id)
		defer unlock()
	}
	var contextPublished bool
	defer func() {
		if !contextPublished && id != "" && s.cfg.Commands != nil {
			s.cfg.Commands.Retire(id)
		}
	}()
	// The session's MCP broker attachment, committed only once the session is
	// published below. A debug session never attaches, and an agent-bound one
	// only for its gateway tools.
	if opts.debugTargetID == "" && s.attachesBroker(opts.agentDefinitionName != "") {
		if id == "" {
			id = mintID()
		}
		unlockBroker := s.brokerMu.lock(id)
		defer unlockBroker()
		broker, err = s.openBrokerAttachment(ctx, id, "", false)
		if err != nil {
			return nil, err
		}
		defer s.finalizeBrokerAttachment(broker, &committed)
	}
	switch {
	case opts.agentDefinitionName != "":
		// Agent-bound sessions (ADR 0353) attach to the MCP broker only for
		// the gateway tools of the servers their definition references (#2938);
		// callAgentDefSessionEngine passes the factory no other broker route.
		// workspace (this createPerSessionEngine call's own param, resolved by
		// createSession via PlacementGovernanceRoot) is THIS session's own bound
		// governance root — attached to ctx so a placement-aware extension
		// (memory: project, AC2.5) can scope itself to it instead of the
		// deployment-wide cfg.Workspace. "" for profile: "no-fs" (AC2.6).
		factoryDone := creatediag.Begin(ctx, "engine_factory")
		acquire := s.executionWorkspaceAcquirer(owner, placement.Ref)
		res, err = s.callAgentDefSessionEngine(ctx, id, owner, acquire, sel, profile, workspace, mode, limits, opts.agentDefinitionName, brokerTools(broker))
		// Like ordinary creates, only this reserved unpublished attempt may reactivate.
		if errors.Is(err, ErrCommandBindingRetired) && s.cfg.SessionContextEngine != nil {
			if resolver, ok := s.cfg.Commands.(executionWorkspaceCommandSourceResolver); ok {
				err = resolver.ActivateWithExecutionWorkspace(ctx, id, owner.Clone(), string(profile), acquire)
			} else if s.cfg.Commands != nil {
				err = s.cfg.Commands.Activate(ctx, id, owner.Clone(), string(profile))
			}
			if err == nil {
				res, err = s.callAgentDefSessionEngine(ctx, id, owner, acquire, sel, profile, workspace, mode, limits, opts.agentDefinitionName, brokerTools(broker))
			}
		}
		factoryDone(err)
		if err == nil {
			// ADR 0353 tighten-only clamps (AC1.12/AC1.13): the factory alone
			// resolved the bound def's own configured Limits/permissionMode
			// ceiling (opaque to this adapter, which knows nothing of AgentDef).
			// Reassigning `mode`/`limits` here — not merely res's own cached
			// fields — is what makes the clamp the session's ACTUAL enforced
			// posture: newCreatedSession below persists these locals verbatim.
			mode = res.BuiltForMode
			if res.Limits != nil {
				limits = *res.Limits
			}
		}
	case opts.debugTargetID != "":
		debugTarget, err = s.cfg.Store.Load(ctx, opts.debugTargetID)
		if err != nil || debugTarget == nil || s.authorizeSession(ctx, debugTarget) != nil {
			return nil, fmt.Errorf("%w: debug target is unavailable", ErrNotFound)
		}
		if debugTarget.Incarnation() != opts.debugTargetIncarnation {
			return nil, fmt.Errorf("%w: debug target incarnation changed during creation", ErrFailedPrecondition)
		}
		res, err = requireSessionEngine(s.cfg.DebugSessionEngine(ctx, sel, profile, mode, opts.debugTargetID, session.DebugTargetFingerprint(debugTarget), debugTarget.Owner, opts.debugMCPServers, nil))
	default:
		factoryDone := creatediag.Begin(ctx, "engine_factory")
		acquire := s.executionWorkspaceAcquirer(owner, placement.Ref)
		res, err = s.callSessionEngine(ctx, id, owner, acquire, sel, specs, profile, workspace, mode, brokerTools(broker), nil)
		// Only this reserved, unpublished create may retry a retired attempt.
		// Ordinary rehydration must wait for explicit owner-authorized Load.
		if errors.Is(err, ErrCommandBindingRetired) && s.cfg.SessionContextEngine != nil {
			if resolver, ok := s.cfg.Commands.(executionWorkspaceCommandSourceResolver); ok {
				err = resolver.ActivateWithExecutionWorkspace(ctx, id, owner.Clone(), string(profile), acquire)
			} else if s.cfg.Commands != nil {
				err = s.cfg.Commands.Activate(ctx, id, owner.Clone(), string(profile))
			}
			if err == nil {
				res, err = s.callSessionEngine(ctx, id, owner, acquire, sel, specs, profile, workspace, mode, brokerTools(broker), nil)
			}
		}
		factoryDone(err)
	}
	if err != nil {
		// Factory maps an unknown/unavailable provider to ErrInvalidArgument; any
		// error is propagated as-is for the caller to map to a status.
		return nil, err
	}
	if carried.brokerKeysPresent {
		if key, overlaps := workspaceEnrollmentRegistrationOverlap(carried.brokerKeys, carried.authority.CapabilitySet.Tools, res.NonBrokerRegistrationKeys); overlaps {
			if res.Close != nil {
				_ = res.Close()
			}
			return nil, &WorkspaceEnrollmentCollisionError{Key: key}
		}
	}
	eng, closeFn := res.Engine, res.Close
	// All-or-nothing client MCP on the wire path, before a non-broker id is minted
	// or anything is persisted: a caller that asked for tools must not be handed a
	// session quietly missing them. Teardown uses the same closeFn idiom as every
	// other rejection below, so a refused create leaks neither a connection nor a
	// registry slot.
	if err := verifyClientMCPMounted(specs, res.MountedClientMCP, opts.clientMCPStrict); err != nil {
		if closeFn != nil {
			_ = closeFn()
		}
		return nil, err
	}
	if id == "" {
		id = mintID()
	}
	sess, err := newCreatedSession(id, mode, placement.Ref, limits, s.cfg.Now(), opts)
	if err != nil {
		if closeFn != nil {
			_ = closeFn()
		}
		return nil, fmt.Errorf("server: create session metadata: %w", err)
	}
	if opts.idSet && opts.agentDefinitionName != "" && retryRequest != nil {
		sess.AgentCreateIntent = retryRequest.agentIntentFingerprint()
	}
	if broker != nil {
		sess.ExternalBinding = broker.attachment.Binding()
	}
	// Persist the neutral provider+model selector and the profile as write-once
	// creation labels on the aggregate, so a restarted process re-derives the SAME
	// per-session engine via the factory (rehydrateSession) instead of falling to the
	// default-provider floor / inferring the profile from the empty-workspace pun.
	if err := s.setPerSessionLabels(sess, sel, profile, owner, opts, res, carried); err != nil {
		if closeFn != nil {
			_ = closeFn()
		}
		return nil, err
	}
	if opts.execution.Kind == PlacementSelectorTemplate {
		sess.ExecutionTemplateID, sess.ExecutionTemplateRevision = opts.execution.ID, opts.execution.Revision
	}
	if debugTarget != nil {
		sess.DebugTargetFingerprint = session.DebugTargetFingerprint(debugTarget)
	}
	if placement != nil {
		sess.Placement = canonicalPlacementMetadata(*placement)
	}
	s.setTitleGenerationEligibility(sess, sel)
	stampExecutionCapabilities(
		sess,
		eng,
		placement.Environment,
		placement.AdmittedCapabilities,
	)
	if err := checkEffectiveCapabilities(opts.capabilities, sess); err != nil {
		if closeFn != nil {
			_ = closeFn()
		}
		return nil, err
	}
	if err := seedCarryover(sess, carrySnap); err != nil {
		if closeFn != nil {
			_ = closeFn()
		}
		return nil, err
	}

	// Authoritative cap check under the SAME lock as the insert (TOCTOU-safe): if
	// the registry filled between the pre-check and here, tear the freshly-built
	// engine down rather than exceed the cap. This is BEFORE the Store.Save, so a
	// cap rejection leaves NO orphan session in the store.
	s.lockMakingEngineRoom()
	if len(s.sessionEngines) >= s.cfg.MaxSessionEngines {
		s.mu.Unlock()
		if closeFn != nil {
			_ = closeFn()
		}
		return nil, fmt.Errorf("%w: %d", ErrTooManySessionEngines, s.cfg.MaxSessionEngines)
	}
	// Reserve the slot under the lock so a concurrent create cannot also claim it,
	// then persist OUTSIDE the lock (no I/O under the mutex). If the persist fails,
	// evict the reservation and tear the engine down.
	s.sessionEngines[sess.ID] = &sessionEngine{
		engine:                   eng,
		caps:                     res.Capabilities,
		providerID:               res.ProviderID,
		modelID:                  res.ModelID,
		reasoningEffort:          res.ReasoningEffort,
		requestedReasoningEffort: res.RequestedReasoningEffort,
		builtForMode:             res.BuiltForMode,
		builtFor:                 &sel,
		runtimeRevision:          res.RuntimeRevision,
		close:                    closeFn,
		lastUsed:                 s.cfg.Now(),
	}
	if len(specs) > 0 {
		s.clientMCPSpecs[sess.ID] = append([]MCPServerSpec(nil), specs...)
	}
	s.mu.Unlock()

	persisted, perr := s.persistCreatedSession(ctx, sess, owner, retryRequest)
	if perr != nil || persisted != sess {
		// The engine was built and the slot reserved but this newly-built session
		// was not published: evict the slot and environment. On an idempotent
		// cross-service retry, persisted is the already-published winner.
		s.mu.Lock()
		delete(s.sessionEngines, sess.ID)
		delete(s.sessionEnvironments, sess.ID)
		delete(s.clientMCPSpecs, sess.ID)
		s.mu.Unlock()
		if closeFn != nil {
			_ = closeFn()
		}
		if perr == nil && persisted != nil && placement != nil && placement.Commit != nil {
			commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			commitErr := placement.Commit(commitCtx)
			cancelCommit()
			if commitErr != nil {
				s.logPlacementProviderError(ctx, "commit collided reference", commitErr)
				return persisted, fmt.Errorf("%w: session %q persisted but reference publication must be retried", ErrInternal, sess.ID)
			}
		}
		return persisted, perr
	}
	s.installSessionPlacement(sess.ID, *placement, opts.placementEnvironmentOverride)
	*publishedPlacement = true
	contextPublished = true
	if placement != nil && placement.Commit != nil {
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		commitErr := placement.Commit(commitCtx)
		cancelCommit()
		if commitErr != nil {
			s.logPlacementProviderError(ctx, "commit reference", commitErr)
			return sess, fmt.Errorf("%w: session %q persisted but reference publication must be retried", ErrInternal, sess.ID)
		}
	}
	if broker != nil {
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), engineCloseTimeout)
		commitErr := s.commitBrokerAttachment(commitCtx, id, broker)
		cancelCommit()
		if commitErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrInternal, commitErr)
		}
		committed = true
	}
	return sess, nil
}

// capabilities reports which optional features THIS service has actually built,
// for the CreateSession response. It is the single source of truth for the
// client's honest-UI affordances; it reads the wired Config seams and the engine
// catalog (NOT a static list) so it can never claim a feature the server did not
// register. Tool presence is checked by the tools' registered names via
// Engine.HasTool, which is nil-safe (a nil engine/catalog yields the tool caps as
// false). The names are referenced from each owning package's exported constant
// — memorytools.RememberToolName (engine/adapter/memorytools),
// skillfs.ToolName (engine/adapter/skillfs), tool.ShellToolName
// (fstools.NewShellTool) — so the cap links to the registered name
// at COMPILE time and cannot drift on a rename.
func (s *Service) capabilities() *mecatlv1.ServerCapabilities {
	has := func(name string) bool {
		return s.cfg.Engine != nil && s.cfg.Engine.HasTool(name)
	}
	// Multimodal prompt-input caps come from the composition-computed DEFAULT
	// intersection (catalog ∩ adapter for the default provider+model), NOT the bare
	// engine.Capabilities() (which is adapter-only and would re-introduce the catalog
	// gap). The zero value (text-only) is the safe default for a child/member service
	// with no provider. This is the SAME DefaultCapabilities ProviderCapabilities()
	// returns, so compatibility discovery and the ACP gate share ONE source.
	pcaps := s.cfg.DefaultCapabilities
	return &mecatlv1.ServerCapabilities{
		Mcp:           s.cfg.MCPProvider != nil,
		SlashCommands: s.cfg.Commands != nil,
		Teams:         s.cfg.MemberEngine != nil,
		Agents:        len(s.cfg.Agents) > 0,
		Soul:          s.cfg.Soul != nil,
		UserModel:     s.cfg.UserModel != nil,
		// ModelSelection advertises "the client should offer the model picker". It
		// is true when either the inventory is already non-empty OR an on-demand
		// model refresher is wired (composition wires one whenever ≥1 available
		// provider has a live lister). The refresher arm matters because the
		// inventory is seeded from the CATALOG at Build and filled for UNCATALOGUED
		// providers (e.g. the ToolHive gateway, OpenCode Go) only by the ASYNC live
		// refresh — so a session created in the create-races-the-swap window would
		// otherwise read len(currentModels())==0 and freeze ModelSelection=false for
		// its whole life (caps are read once at CreateSession, never refetched). This
		// matches the client's documented semantics ("true when ≥1 provider is
		// available"); opening the picker fires ListModels, which runs the refresher
		// and populates the list, and the empty-list state is handled gracefully.
		ModelSelection:      len(s.currentModels()) > 0 || s.modelsRefresher.Load() != nil,
		Memory:              has(memorytools.RememberToolName),
		Skills:              has(skillfs.ToolName),
		Shell:               has(tool.ShellToolName),
		Image:               pcaps.Image,
		Audio:               pcaps.Audio,
		Posture:             s.cfg.Posture,
		ProjectTrusted:      s.cfg.ProjectTrusted,
		SubagentAskReviewer: s.cfg.SubagentAskReviewer,
		Worktrees:           s.placementDiscoveryAvailable(),
		Reflection:          s.cfg.ReflectSession != nil,
		LearningProposals:   s.cfg.Proposals != nil,
		LearnedSkills:       s.cfg.LearnedSkills != nil,
		Scheduling:          s.scheduleStore() != nil,
		StorageHealth:       s.cfg.StorageManagementAuthorized != nil && (implementsStorageHealth(s.cfg.Store) || s.scheduleStore() != nil),
		StorageCleanup:      s.cfg.StorageManagementAuthorized != nil && s.maintenanceMutationAvailable() && supportsCleanupDelete(s.cfg.Store),
		ManualDream:         toProtoDreamCapabilities(s.ManualDreamCapabilities()),
		// Steer reads the SAME wired engine knob the runs consult (Deps.EnableSteer
		// via Engine.SteerEnabled) — the advertisement can never claim a steer
		// path the engine did not arm, and it is computed HERE, once, never
		// recomputed per sink (the CreateSession echo and the Session snapshot
		// re-hydration path both carry this one value).
		Steer: s.cfg.Engine != nil && s.cfg.Engine.SteerEnabled(),
		// Manual compaction uses the configured engine, or a per-session engine
		// derived under the same service construction semantics.
		ManualCompaction:    s.cfg.Engine != nil,
		SessionDebug:        s.cfg.DebugSessionEngine != nil,
		DebugMcp:            s.cfg.DebugMCP != nil && s.cfg.DebugMCP(),
		WorkspaceEnrollment: s.cfg.WorkspaceEnrollment,
		McpRefresh:          s.cfg.MCPRefresh != nil,
		ExecutionTemplates:  s.cfg.OwnershipEnforced && s.executionCatalogAvailable(),
	}
}

// CompatibilityInfo returns the deployment's compatibility descriptor: the
// API major, the operator-enabled capabilities, the build's supported feature
// identifiers, and the optional build/deployment labels.
//
// It exists so a client can answer "what is this server?" WITHOUT creating a
// probe session. ServerCapabilities is exposed only by this compatibility
// descriptor; session responses retain only session-specific media capabilities.
//
// The capabilities half REUSES s.capabilities() rather than recomputing a
// parallel projection. That is the load-bearing part: every compatibility
// transport reads the same service value.
//
// The two vocabularies stay SEPARATE by design. capabilities answers "what has
// this operator enabled?" and changes with operator config; features answers
// "what does this build implement?" and changes on upgrade. Folding one into the
// other makes a --no-shell deployment indistinguishable from version skew.
func (s *Service) CompatibilityInfo(ctx context.Context) *mecatlv1.GetCompatibilityInfoResponse {
	return &mecatlv1.GetCompatibilityInfoResponse{
		ApiMajor:     APIMajor,
		Capabilities: s.capabilitiesFor(ctx),
		Features:     serverFeatures(s.featureScope()),
		Deployment:   s.cfg.DeploymentID,
	}
}

// featureScope projects the deployment policy the feature registry filters on.
// It reads the SAME Config values the enforcement seam reads, which is what keeps
// the advertisement and the refusal from disagreeing: client MCP is advertised
// only when the deployment permits it AND wires a classifier, since without one
// ClientMCPFromWire refuses every non-empty list.
func (s *Service) featureScope() FeatureScope {
	return FeatureScope{
		ExactPlanAskControl:      s.cfg.EventLog != nil,
		ClientMCPOnCreate:        s.cfg.ClientMCPOnCreate && s.cfg.ClientMCPPartition != nil,
		SessionActivityInventory: port.SupportsActivityProjection(s.cfg.Store),
		ScheduleSetup:            s.cfg.IdentityBroker != nil && s.schedMgr != nil && s.cfg.ScheduleSetup.Enabled,
		SessionModelSwitch:       s.cfg.SessionEngine != nil,
	}
}

// verifyClientMCPMounted enforces the wire path's ALL-OR-NOTHING client-MCP
// contract: every requested server must appear in the factory's mounted set.
//
// The problem it closes: connecting client MCP is best-effort in composition
// (the host's MCP manager keeps the servers that answered and drops the rest, and returns
// an error only when EVERY one fails). That is right for the ACP adapter, whose
// peer is the operator's own editor and for whom a degraded session beats no
// session. It is wrong for a wire caller, which sees none of composition's WARNs
// and would receive an ordinary session id for a session missing some or all of
// the tools it asked for — with nothing in the response to tell it apart from
// success. Silent partial success is the failure mode worth engineering against.
//
// strict is set only by WithClientMCP, so the ACP path is untouched. When strict
// and servers were requested, an EMPTY mounted set fails: a factory that reports
// nothing has mounted nothing as far as this check can tell, and a guarantee that
// a factory can opt out of by omitting a field is not a guarantee.
//
// The error names the SERVER NAMES that did not mount — client-supplied
// identifiers, which the caller already knows. It carries no URL and, per AC9.5,
// no header value: those are secret-shaped and never appear in an error.
func verifyClientMCPMounted(requested []MCPServerSpec, mounted []string, strict bool) error {
	if !strict || len(requested) == 0 {
		return nil
	}
	mountedSet := make(map[string]struct{}, len(mounted))
	for _, name := range mounted {
		mountedSet[name] = struct{}{}
	}
	var missing []string
	for _, spec := range requested {
		if _, ok := mountedSet[spec.MCPServerName()]; !ok {
			missing = append(missing, spec.MCPServerName())
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %d of %d requested server(s) did not connect: %s",
		ErrClientMCPUnreachable, len(missing), len(requested), strings.Join(missing, ", "))
}

// ClientMCPFromWire is the SINGLE enforcement seam for client-provided MCP
// servers arriving on a session-creating API request. Both wire transports call
// it; neither classifies an entry itself.
//
// Order is load-bearing, and it is the ordinary "400 before 501" shape:
//
//  1. CLASSIFY, unconditionally, through Config.ClientMCPPartition, which the
//     host sets to the classifier the ACP surface also uses. A stdio or sse entry
//     is rejected AS SUCH on every deployment, so "No stdio MCP, ever" (AGENTS.md) stays an
//     invariant of the request shape rather than a downstream consequence of a
//     policy flag that some future composition root might flip. Classification is
//     pure string work: it opens no connection and has no side effect, so running
//     it on a deployment that will refuse anyway costs nothing.
//  2. GATE on the deployment policy. A well-formed request that this deployment
//     does not accept is refused with the typed ErrClientMCPUnsupported
//     (UNIMPLEMENTED / 501), never silently dropped — a client whose servers were
//     quietly ignored would run a session it believes has tools it does not have.
//
// A deployment that sets no ClientMCPPartition has no classifier, so it refuses
// every non-empty list with ErrClientMCPUnsupported: the hook is the only place
// client MCP servers are classified, so its absence closes the feature rather than
// opening it.
//
// An empty list returns an EMPTY grant and no error on EVERY deployment: sending
// no MCP servers is not a use of the feature, so a TCP deployment must not fail an
// ordinary create that merely carries an empty repeated field.
//
// It returns a ClientMCPGrant rather than raw specs so that "these specs were
// classified and permitted" is enforced by the type system: WithClientMCP accepts
// nothing else, and the grant's field is unexported, so this function is the only
// place a non-empty one comes from.
//
// Header values never appear in the returned error (they are secret-shaped).
func (s *Service) ClientMCPFromWire(servers []mcpapi.ClientServer) (ClientMCPGrant, error) {
	if len(servers) == 0 {
		return ClientMCPGrant{}, nil
	}
	if s.cfg.ClientMCPPartition == nil {
		return ClientMCPGrant{}, fmt.Errorf("%w: this deployment has no client MCP classifier", ErrClientMCPUnsupported)
	}
	specs, err := s.cfg.ClientMCPPartition(servers)
	if err != nil {
		return ClientMCPGrant{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	// A nil spec is a fault in the host's classifier, not in the request. Refuse it
	// here so no later read of a spec's name can panic, whatever the host wired.
	if slices.Contains(specs, MCPServerSpec(nil)) {
		return ClientMCPGrant{}, errors.New("server: the client MCP classifier returned a nil spec")
	}
	if !s.cfg.ClientMCPOnCreate {
		return ClientMCPGrant{}, fmt.Errorf("%w: this API surface is reachable over TCP; client-provided MCP servers require a UNIX-socket listener with HTTP disabled", ErrClientMCPUnsupported)
	}
	return ClientMCPGrant{specs: specs}, nil
}

// CreateSessionWithMCP creates a session that mounts the client-provided
// streaming-HTTP MCP servers (specs) for the lifetime of that session, via a
// PER-SESSION engine. It is the ACP session/new entry for an editor that supplies
// mcpServers.
//
//   - With NO specs it takes the same path as CreateSession: the session uses the
//     SHARED engine unless Config.MCPBroker or Config.LearnedSkills forces a
//     per-session engine.
//   - A per-session engine REQUIRES Config.SessionEngine or
//     Config.SessionEngineWithTools (else ErrInvalidArgument: "per-session engine
//     not supported"); it is built via that factory and, on success, registered
//     under the new session id so StartRun routes the session's runs to it. A
//     factory error is returned as-is (the caller maps it).
//
// The per-session engine's MCP manager is torn down by CloseSession (editor
// disconnect) or by the Service's Close.
func (s *Service) CreateSessionWithMCP(ctx context.Context, mode session.PermissionMode, limits session.Limits, specs []MCPServerSpec) (*session.Session, error) {
	// Thin wrapper over the generalized create path with the ZERO provider
	// selector and the DEFAULT profile: no specs uses the shared engine (today's
	// behaviour), specs build a per-session engine. The zero selector leaves the
	// per-session engine bound to the DEFAULT provider. (ACP carries no
	// profile — every ACP session is the default filesystem profile.)
	return s.createSession(ctx, mode, limits, ProviderSelector{}, specs, ProfileDefault, createSessionOpts{})
}

// SetSessionEnvironment registers a per-session Environment OVERRIDE for id, so a
// subsequent StartRun uses env as the COMPLETE execution environment (Workspace +
// optional bound CommandRunner + accurate ref) instead of building one from the
// shared factories. It is the seam the ACP adapter uses to route a session's file
// I/O through the editor's fs/* buffers: the ACP adapter constructs a complete
// shell-less Environment (a real-filesystem Workspace rooted at the session cwd
// with a local ref, but NO command runner — the editor provides no shell) and
// registers it here. A second call for the same id replaces the override. The
// override is evicted by CloseSession (and drained by Close), so the caller MUST
// pair it with CloseSession on the owning connection's teardown (the ACP adapter
// tracks the session and does this on disconnect). The gRPC/HTTP surfaces never
// call this, so their environment path is unchanged (issue #462 phase-2 finding #2).
func (s *Service) SetSessionEnvironment(id session.SessionID, env tool.Environment) {
	s.mu.Lock()
	_, ownsPlacement := s.sessionEnvironmentCloses[id]
	s.mu.Unlock()
	if ownsPlacement {
		s.updateSessionEnvironment(id, env)
		return
	}
	s.setSessionEnvironment(id, env, nil)
}

func (s *Service) updateSessionEnvironment(id session.SessionID, env tool.Environment) {
	s.mu.Lock()
	s.sessionEnvironments[id] = env
	s.mu.Unlock()
}

func (s *Service) setSessionEnvironment(id session.SessionID, env tool.Environment, closeFn func() error) {
	s.mu.Lock()
	priorClose := s.sessionEnvironmentCloses[id]
	s.sessionEnvironments[id] = env
	if closeFn == nil {
		delete(s.sessionEnvironmentCloses, id)
	} else {
		s.sessionEnvironmentCloses[id] = closeFn
	}
	s.mu.Unlock()
	if priorClose != nil {
		_ = priorClose()
	}
}

// CloseSession tears down the per-session engine registered for id (if any) and
// removes it from the registry. It is idempotent: an id with no per-session
// engine is a no-op. The ACP adapter calls it when an editor disconnects so a
// session's client-provided MCP manager does not outlive the session.
//
// SAFE under an in-flight run (so it needs no run-aware guard like the team path):
// the close func is the MCP manager's Close, a GRACEFUL shutdown — the underlying
// go-sdk ClientSession.Close "prevents new requests from being handled, and WAITS
// for ongoing requests to return" before terminating the connection, and is
// documented idempotent + concurrency-safe. A disconnect that races a live
// engine.Run dispatching an MCP tool call therefore does NOT yank the connection
// mid-call: Close blocks until that CallTool returns (or the jsonrpc2 layer retires
// it with an error response the remoteTool maps to a model-facing error). The
// editor disconnect already implies the run is being abandoned, so blocking briefly
// for the in-flight call to unwind is the correct, leak-free behaviour.
func (s *Service) CloseSession(id session.SessionID) {
	unlockEntry := s.runEntryMu.lock(id)
	defer unlockEntry()
	s.closeSessionAuthorized(id)
}

// closeSessionAuthorized performs the authorization-settlement teardown. The
// caller must already hold runEntryMu for id: CloseSession itself acquires it
// for direct callers (e.g. the ACP disconnect path), while EndSession already
// holds it across its live-run precondition check and calls this directly to
// avoid re-locking the non-reentrant per-id mutex.
//
// A session this process already definitively lost (lostOwnership[id] set by
// onLeaseLost) skips the reaffirm/settle step as an optimization: it is closing
// this session anyway, so there is nothing to gain from a real re-Acquire just
// to immediately Release it again, and settleAuthorizationLocked is a no-op
// unless this process is mid external-authorization, which it cannot be once
// it has lost the lease. (acquireLease/reaffirmLease still fail fast on the
// tombstone for every OTHER caller — the one narrow exception is
// acquireMutationLeaseForStaleSettle/SettleIfStale, see lostOwnership's field
// doc comment — but skipping the round trip here is still correct and
// cheaper.) closeSessionLocal itself is already safe to call in this state —
// releaseLease guards on lease validity and never re-releases a hold onLeaseLost
// already invalidated, and it unconditionally clears the tombstone too, so
// CloseSession remains a recovery path regardless.
func (s *Service) closeSessionAuthorized(id session.SessionID) {
	s.mu.Lock()
	_, alreadyLost := s.lostOwnership[id]
	s.mu.Unlock()

	if !alreadyLost {
		if err := s.acquireLease(context.Background(), id); err != nil {
			if errors.Is(err, ErrSessionLeasedElsewhere) {
				// Another process owns the session, so this one is not mid
				// authorization for it and has nothing to settle. Release whatever
				// this process built for it locally (typically the engine it built
				// when it served CreateSession) instead of keeping it against
				// MaxSessionEngines; the owner keeps the lease and its own state.
				unlockBroker := s.brokerMu.lock(id)
				s.detachUnownedSessionLocal(id, nil)
				unlockBroker()
				return
			}
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "session close authorization settlement deferred",
				"session", string(id), "err", err.Error())
			return
		}
		if err := s.settleAuthorizationLocked(context.Background(), id); err != nil {
			return // settlement logged the persistence/authority failure; retain attachment + lease for retry.
		}
	}
	s.stopAuthorizationExpiry(id)
	unlockBroker := s.brokerMu.lock(id)
	defer unlockBroker()
	s.closeSessionLocal(id)
}

// closeSessionLocal releases only process-local ownership. The caller must hold
// brokerMu for id so no engine can borrow and install the attachment while it is
// being closed. It also takes leaseLossMu for id (JAORMX's follow-up on the
// #1334 panel fix): this is the ONE place that unconditionally clears
// lostOwnership[id] outside onLeaseLost/ReconcileLeaseLossTombstone, and every
// caller (CloseSession/EndSession via closeSessionAuthorized, DeleteSession,
// DeleteSessionForRetentionCandidate, DeleteSessionForRetention) already holds
// runEntryMu for id — never leaseLossMu — so taking it here in the FIXED order
// runEntryMu → leaseLossMu introduces no new cycle (onLeaseLost/
// ReconcileLeaseLossTombstone never take runEntryMu, per onLeaseLost's own doc
// comment). Without this, a close racing a trial reconcile could clear the
// tombstone and let a new real Acquire begin while the trial's own Release was
// still in flight — the same same-id Acquire/Release overlap leaseLossMu
// exists to prevent, just reached via a second writer of the tombstone.
func (s *Service) closeSessionLocal(id session.SessionID) {
	s.releaseSessionLocal(id, nil)
}

// releaseSessionLocal is closeSessionLocal's body. A nil unowned guard is the
// explicit close: it also clears the lost-owner tombstone and releases this
// process's lease. A non-nil guard is reclamation of a session this process
// does not own (detachUnownedSessionLocal): the guard runs under s.mu with
// leaseLossMu held and must report true for anything to be released, and the
// tombstone and lease bookkeeping are left exactly as they are. Reports whether
// local state was released.
func (s *Service) releaseSessionLocal(id session.SessionID, unowned func() bool) bool {
	unlockLeaseLoss := s.leaseLossMu.lock(id)
	defer unlockLeaseLoss()

	if unowned != nil {
		s.mu.Lock()
		ok := unowned()
		s.mu.Unlock()
		if !ok {
			return false
		}
	}
	// Release composition-owned session-scoped state first (e.g. the per-session
	// learned permission rules) so it never outlives the session, even if the
	// per-session engine teardown below is a no-op for this id.
	if unowned == nil {
		if s.cfg.OnCloseSession != nil {
			s.cfg.OnCloseSession(id)
		}
	} else if s.cfg.OnReleaseSession != nil {
		// Reclaiming an unowned session is not ending it: OnCloseSession would
		// retire state a later rehydration here still needs.
		s.cfg.OnReleaseSession(id)
	}
	s.mu.Lock()
	expiry := s.authorizationExpiry[id]
	delete(s.authorizationExpiry, id)
	se, ok := s.sessionEngines[id]
	if ok {
		delete(s.sessionEngines, id)
	}
	delete(s.instructionSnapshots, id)
	brokerAttachment := s.brokerAttachments[id]
	delete(s.brokerAttachments, id)
	// Drop any per-session environment override too: it closes over the (now
	// disconnecting) connection, so it must not outlive the session. A retained
	// placement handle is detached after releasing the registry lock.
	environmentClose := s.sessionEnvironmentCloses[id]
	delete(s.sessionEnvironmentCloses, id)
	delete(s.sessionEnvironments, id)
	delete(s.clientMCPSpecs, id)
	s.cfg.IdentityAgents.Drop(string(id))
	// Drop the once-per-id approval-replay marker: the
	// OnCloseSession above Forgot this session's learned rules, so a LATER reload of
	// the same id in this process MUST be allowed to replay them from the durable log
	// again — otherwise the replay would short-circuit (marker still set) and leave
	// the rules evicted, re-opening the very re-ask wart 3b kills. Clearing it also
	// keeps the map from growing unbounded on a long-lived server.
	delete(s.replayedApprovals, id)
	// Drop any stored recover-notice (issue #346): a session closed without
	// re-entry after a permanent failure would otherwise leak one entry in the
	// sync.Map; like the approval-replay marker above, clearing it keeps the map
	// from growing unbounded on a long-lived server.
	s.recoverNotices.Delete(id)
	if unowned == nil {
		delete(s.lostOwnership, id)
	}
	s.reviewDetails.clear(id)
	s.mu.Unlock()
	if expiry != nil && expiry.timer != nil {
		expiry.timer.Stop()
	}
	if environmentClose != nil {
		if err := environmentClose(); err != nil {
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "session environment placement close failed")
		}
	}
	if ok && se.close != nil {
		if err := se.close(); err != nil {
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "per-session engine close failed")
		}
	}
	if brokerAttachment != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), engineCloseTimeout)
		_, err := brokerAttachment.Close(closeCtx)
		cancel()
		if err != nil {
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "MCP broker attachment close failed")
		}
	}
	if unowned != nil {
		// This process holds no valid lease for id; never touch lease state
		// another acquirer may have installed since the guard ran.
		return true
	}
	// Stop the session's renewer and release its cross-process lease: the
	// session is ending, so a competitor may now take it over. No-op
	// when no lease is wired or held.
	s.releaseLease(id)
	return true
}

// EndSession is the precondition-checked sibling of CloseSession: the
// surface-facing session-end entry for the gRPC/HTTP transports (the ACP adapter
// calls the void CloseSession directly on disconnect). It verifies the session
// exists and serializes against run admission. A locally registered run owns the
// session until its relay calls FinishRun, so close fails with
// ErrFailedPrecondition without releasing the lease or tearing down any local
// engine, policy, or environment. A persisted awaiting snapshot with no local run
// is not active ownership: teardown releases local resources while leaving the
// durable PendingAsk untouched. Closing an already-released (but still persisted)
// session remains idempotent. EndSession never deletes the persisted snapshot and
// never cancels a run; cancellation is an orthogonal operation.
func (s *Service) EndSession(ctx context.Context, id session.SessionID) error {
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if _, err := s.GetSession(ctx, id); err != nil {
		return err
	}
	s.mu.Lock()
	_, live := s.runs[id]
	s.mu.Unlock()
	if live {
		return fmt.Errorf("%w: session has a local active run", ErrFailedPrecondition)
	}
	s.closeSessionAuthorized(id)
	return nil
}

// Close tears down all per-session engines' MCP managers. It is the Service's
// shutdown hook so a process exit does not leak any per-session MCP connection.
// It is safe to call multiple times.
//
//nolint:gocyclo // shutdown sequences multiple independent teardown phases in order; inherent.
func (s *Service) Close() {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.mu.Lock()
	complete := s.shutdownComplete
	s.mu.Unlock()
	if complete {
		return
	}
	// Fence new acknowledgement-only resumptions before closing run admission.
	// A relay that reserved ownership before this point is in detachedControlWG
	// and will be joined below; a later request fails before publishing a run.
	s.closeDetachedControlAdmission()
	s.Drain()

	// Cross the persistence barrier for every current lifecycle BEFORE
	// shutdownCtx is cancelled. Awaiting snapshots become protected handoff
	// points, and cancelSignaled closes strict controls before any engine observes
	// shutdown cancellation.
	runs, _ := s.snapshotDrainState()
	// Stop and join auxiliary title workers before tearing down their session
	// dependencies. A cancelled in-flight provider call records interruption.
	if s.titleCoordinator != nil {
		s.titleCoordinator.Close()
	}
	// Signal shutdown so in-flight runs (scheduled fires and foreground turns)
	// observe the cancellation and unwind. This fires BEFORE the scheduler stop
	// and before engine-close so runs unblock promptly rather than waiting on
	// the full shutdown sequence.
	s.shutdownCancel()
	s.reviewDetails.clearAll()

	s.prepareAuthorizationClose()

	// Cancel every in-flight run. Awaiting runs are cancelled in memory too, but
	// snapshotDrainState marked preserveDurable before shutdownCtx fired, so the
	// terminal relay cannot overwrite their resumable handoff point.
	for id, rs := range runs {
		s.mu.Lock()
		current := s.runs[id] == rs
		run, admissionCancel := rs.run, rs.admissionCancel
		s.mu.Unlock()
		if !current {
			continue
		}
		if rs.preserveDurable.Load() {
			s.cfg.MutationCapability.preserveHandoff(id)
		}
		if run != nil {
			run.Cancel()
		} else if admissionCancel != nil {
			admissionCancel()
			// No relay owns a provisional admission. Close its execution slot here so
			// an AcquireRun that returns after cancellation releases its late handle.
			s.teardownExecution(rs)
		}
	}
	s.waitDetachedControlRelays()

	// Stop the scheduler FIRST so in-flight fires drain while the service is
	// still alive to serve them (the FireFunc drives StartRunContent on this
	// Service). Stop cancels the tick loop, joins in-flight fires (with a grace),
	// and releases the leader lease. The scheduler lives on the embedded
	// scheduleManager as an atomic pointer; nil-safe (no scheduler
	// wired, or no manager at all). Read via HasScheduler + the manager's
	// atomic pointer — no s.mu (the manager's atomic is the single truth).
	if m := s.schedMgr; m != nil {
		if sch := m.activeScheduler(); sch != nil {
			_ = sch.Stop()
		}
	}
	// Stop every attached durable watch so no pump goroutine outlives
	// the Service, and refuse later attachments. A shutdown cancel is a CLEAN end,
	// not a gap: no append failed, so the stream simply ends and the client
	// reconnects with its cursor.
	s.closeWatches()

	s.mu.Lock()
	engines := s.sessionEngines
	s.sessionEngines = make(map[session.SessionID]*sessionEngine)
	s.instructionSnapshots = nil
	teams := s.teams
	s.teams = make(map[string]*teamState)
	brokerAttachments := s.brokerAttachments
	s.brokerAttachments = make(map[session.SessionID]brokercontract.Attachment)
	// Drop all per-session environment overrides on shutdown and retain their
	// placement detach callbacks for exactly-once cleanup outside the lock.
	environmentCloses := s.sessionEnvironmentCloses
	s.sessionEnvironmentCloses = make(map[session.SessionID]func() error)
	s.sessionEnvironments = make(map[session.SessionID]tool.Environment)
	s.clientMCPSpecs = make(map[session.SessionID][]MCPServerSpec)
	s.cfg.IdentityAgents.Close()
	// Close all per-session event subscriptions so subscriber goroutines can exit
	// cleanly. Close owns both shutdown and channel closure while holding subMu: a
	// publisher holds subMu.RLock through its send, so no send can race close.
	s.subMu.Lock()
	s.subscriptionsClosed = true
	for _, m := range s.subscriptions {
		for _, ch := range m {
			close(ch)
		}
	}
	s.subscriptions = make(map[session.SessionID]map[int64]chan session.Event)
	s.subMu.Unlock()
	// Snapshot the held-lease ids so we can stop renewers + release each outside
	// the guard (releaseLease re-takes s.mu).
	leasedIDs := make([]session.SessionID, 0, len(s.heldLeases))
	for id := range s.heldLeases {
		leasedIDs = append(leasedIDs, id)
	}
	runOperationReleases := make([]func(), 0, len(s.runs))
	for _, rs := range s.runs {
		// Awaiting is deliberately left parked across shutdown and performs no MCP
		// work. A completed run has also settled its provider/tool operation even if
		// a caller omitted FinishRun. Every other pin stays attached to
		// removeRunState so runtime closure cannot overtake live work or admission.
		settled := rs.awaiting.Load() || (rs.run != nil && rs.run.Outcome() == agent.RunOutcomeCompleted)
		if settled && rs.operationRelease != nil {
			runOperationReleases = append(runOperationReleases, rs.operationRelease)
			rs.operationRelease = nil
		}
	}
	s.mu.Unlock()
	for _, release := range runOperationReleases {
		release()
	}

	// Close every per-session engine in a goroutine with a BOUNDED timeout so a
	// stuck engine close (e.g. a wedged MCP transport) cannot stall shutdown
	// unboundedly. On timeout the goroutine is abandoned (best-effort) and a
	// WARN is logged; the leases still release so the process can exit.
	s.waitBounded(func() {
		for _, se := range engines {
			if se.close != nil {
				if err := se.close(); err != nil {
					s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "per-session engine close failed during shutdown")
				}
			}
		}
	}, "timed out waiting for per-session engine close; abandoning")
	attachmentCtx, cancelAttachments := context.WithTimeout(context.Background(), engineCloseTimeout)
	var attachmentWG sync.WaitGroup
	for _, attachment := range brokerAttachments {
		attachmentWG.Add(1)
		go func() {
			defer attachmentWG.Done()
			if _, err := attachment.Close(attachmentCtx); err != nil {
				s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "MCP broker attachment close failed during shutdown")
			}
		}()
	}
	attachmentWG.Wait()
	cancelAttachments()

	for _, team := range teams {
		if team.releasePlacement != nil {
			team.releasePlacement()
		}
	}
	for _, closeEnvironment := range environmentCloses {
		if closeEnvironment != nil {
			if err := closeEnvironment(); err != nil {
				s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "session environment placement close failed during shutdown")
			}
		}
	}
	// Stop every renewer and release every held cross-process lease on shutdown,
	// so a restarted process can take the sessions over
	// without waiting out the TTL. Best-effort (detached short-timeout ctx).
	for _, id := range leasedIDs {
		s.releaseLease(id)
	}
	s.mu.Lock()
	s.shutdownComplete = true
	s.mu.Unlock()
}

// Drain arms the drain gate (mecak8s): subsequent run-entries
// (StartRunContent / resumeFromAwaiting via acquireLease) are rejected with
// ErrUnavailable so a shutting-down replica stops accepting new runs and a
// rolling update steers traffic to a survivor. It is idempotent and safe to
// call from a signal handler or the /drain HTTP endpoint. In-flight runs are
// NOT cancelled here — that is the bounded GracefulStop's job in the cmd
// binary; Drain only gates new entries. The gate is one-way: there is no
// un-drain (a draining replica is retiring).
func (s *Service) Drain() {
	// Close admission and snapshot provisional cancellations under the same lock
	// used by promotion, so a run cannot cross from provisional to provider-start
	// after the drain gate wins.
	s.mu.Lock()
	s.draining.Store(true)
	if s.drainCancel != nil {
		s.drainCancel()
	}
	type provisionalRun struct {
		id session.SessionID
		st *runState
	}
	var provisional []provisionalRun
	for id, st := range s.runs {
		if st.run == nil && st.admissionCancel != nil {
			provisional = append(provisional, provisionalRun{id: id, st: st})
		}
	}
	s.mu.Unlock()
	for _, pending := range provisional {
		s.cancelRegisteredRunState(pending.id, pending.st, nil, true)
	}
	// Arm the scheduler's drain gate too so no NEW fires start mid-tick during
	// shutdown (in-flight fires complete or are cancelled by Close's Stop).
	// The scheduler lives on the embedded scheduleManager as an
	// atomic pointer; nil-safe (no scheduler wired, or no manager at all).
	if m := s.schedMgr; m != nil {
		if sch := m.activeScheduler(); sch != nil {
			sch.Drain()
		}
	}
}

func (s *Service) snapshotDrainState() (map[session.SessionID]*runState, []session.SessionID) {
	s.mu.Lock()
	runs := make(map[session.SessionID]*runState, len(s.runs))
	for id, st := range s.runs {
		runs[id] = st
	}
	leaseOnly := make([]session.SessionID, 0, len(s.heldLeases))
	for id := range s.heldLeases {
		if _, live := runs[id]; !live {
			leaseOnly = append(leaseOnly, id)
		}
	}
	s.mu.Unlock()

	// Do not hold s.mu while taking persistMu: Persist takes them in the opposite
	// order to revalidate registry identity after its potentially blocking save.
	for id, st := range runs {
		st.persistMu.Lock()
		s.mu.Lock()
		current := s.runs[id] == st
		if current {
			// A caller control that crossed persistMu first owns the disposition.
			// Preserve only an unresolved, successfully persisted handoff that
			// shutdown itself is about to cancel in memory.
			if st.awaiting.Load() && st.awaitingAskID != "" && !st.cancelSignaled && st.resolvedAskID == "" && !st.terminalEventAdmitted {
				st.preservedAskID = st.awaitingAskID
				st.preserveDurable.Store(true)
			}
			st.cancelSignaled = true
		}
		s.mu.Unlock()
		st.persistMu.Unlock()
	}
	return runs, leaseOnly
}

// GracefulDrain settles locally-owned runs after closing admission. Executing
// runs are cancelled and must be joined by their relay (FinishRun) before their
// terminal aggregate is persisted and their lease is explicitly released.
// Awaiting runs are cancelled only in memory: preserveDurable prevents the relay
// from replacing the already-persisted PendingAsk handoff point. A context
// timeout invalidates local mutation capability and stops renewal, but never
// explicitly releases an unjoined run's lease; TTL then governs takeover.
func (s *Service) GracefulDrain(ctx context.Context) error {
	s.Drain()

	runs, leaseOnly := s.snapshotDrainState()

	// Ownership with no local run is already settled (including an unattended
	// durable awaiting snapshot), so it can hand off immediately.
	for _, id := range leaseOnly {
		s.releaseLease(id)
	}
	for id, st := range runs {
		if st.run != nil {
			// The already-persisted awaiting snapshot is the handoff point. Deny
			// the engine's terminal cancellation save before cancelling it.
			if st.preserveDurable.Load() {
				s.cfg.MutationCapability.preserveHandoff(id)
			}
			st.run.Cancel()
		} else if st.admissionCancel != nil {
			st.admissionCancel()
		}
	}

	pending := make(map[session.SessionID]*runState, len(runs))
	settled := make(chan session.SessionID, len(runs))
	for id, st := range runs {
		pending[id] = st
		go func(id session.SessionID, done <-chan struct{}) {
			select {
			case <-done:
				settled <- id
			case <-ctx.Done():
			}
		}(id, st.settled)
	}
	settle := func(id session.SessionID) {
		st, ok := pending[id]
		if !ok {
			return
		}
		delete(pending, id)
		st.persistMu.Lock()
		preserveDurable := st.preserveDurable.Load()
		st.persistMu.Unlock()
		if !preserveDurable {
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseAcquireTimeout)
			if s.mutationLeaseHeld(id) {
				if err := s.saveSession(saveCtx, st.sess); err != nil {
					s.cfg.Diagnostics.Log(saveCtx, port.LevelWarn, "drain persistence failed; prior durable state remains authoritative",
						"session", string(id), "err", err.Error())
				}
			}
			cancel()
		}
		s.releaseLease(id)
	}
	for len(pending) > 0 {
		select {
		case id := <-settled:
			settle(id)
		case <-ctx.Done():
			// A settlement may race the timeout. Recheck every pending lifecycle
			// directly before deciding which genuinely unjoined owners retain TTL.
			for id, st := range pending {
				select {
				case <-st.settled:
					settle(id)
				default:
				}
			}
			for pendingID := range pending {
				s.retainLeaseForTTL(pendingID)
			}
			return ctx.Err()
		}
	}
	return nil
}

// retainLeaseForTTL stops renewal and invalidates local mutation authority while
// leaving ownership unreleased for process-death/TTL takeover.
func (s *Service) retainLeaseForTTL(id session.SessionID) {
	s.mu.Lock()
	h := s.heldLeases[id]
	if h != nil && h.valid {
		h.valid = false
		s.cfg.MutationCapability.Invalidate(id)
	}
	s.mu.Unlock()
	if h != nil {
		h.cancel()
	}
}

// SetScheduler, SetScheduleMinInterval, HasScheduler, and ScheduleManager are
// defined in schedule.go — the *Service's thin delegating schedule surface.
// They forward to the embedded scheduleManager (s.schedMgr); the
// manager holds the cadence floor + the late-set in-process scheduler.

// Diagnostics returns the operational diagnostics sink the Service was
// configured with. It is the read-side accessor composition (the scheduler's
// FireFunc) uses to WARN on a non-fatal degradation (e.g. a carried-context
// prior-session-load failure that degrades to fresh-context). A NopDiagnostics
// is returned when none was wired (the constructor guarantees non-nil, so this
// is belt-and-suspenders).
func (s *Service) Diagnostics() port.Diagnostics {
	return s.cfg.Diagnostics
}

// OwnershipEnforced reports whether caller ownership is active. Composition
// uses it only where ownerless persisted metadata must fail closed before
// reconstructing a caller context; resource decisions still flow through
// ownsResource/authorizeSession.
func (s *Service) OwnershipEnforced() bool {
	return s.cfg.OwnershipEnforced
}

// IsDraining reports whether the drain gate is armed. It is the read-side
// companion to Drain: a cmd binary's dynamic ReadyFunc (mecak8s /readyz)
// closes over it so readiness flips to not-ready the moment Drain is armed,
// without coupling the probe to the Service's internal atomic. It is the
// ReadyFunc's read; ActiveRuns is the "how many in flight" figure. Safe to
// call from a signal handler / HTTP handler goroutine.
func (s *Service) IsDraining() bool {
	return s.draining.Load()
}

// ActiveRuns reports the number of sessions this process is actively driving —
// the count of held session leases (one per live run-entry). It is the
// "draining: N active runs" figure a graceful shutdown logs after Drain, so the
// operator can see how many in-flight runs the bounded GracefulStop will
// cancel. Zero (or no lease wired) means nothing is in flight.
func (s *Service) ActiveRuns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.heldLeases)
}

// storagePinger is a store that can report its own readiness (e.g.
// redisstore.Store). A store without a backend to ping (memstore, jsonlstore,
// grpcdriver) does not implement it, and StorageReady treats it as always
// ready — readiness is then drain-gated only.
type storagePinger interface {
	Ping(ctx context.Context) error
}

// StorageReady reports whether the session store is reachable. It is the
// readiness probe the cmd binary's ReadyFunc closes over, so /readyz tests the
// SAME store the Service serves traffic through (not a second client opened in
// the binary). A non-pinging store (memstore, jsonlstore, grpcdriver — no
// Ping method) is treated as always ready; a Redis store's Ping determines
// readiness. The caller should bound ctx (e.g. 2s) so a stalled backend fails
// the probe quickly rather than wedging readiness.
func (s *Service) StorageReady(ctx context.Context) bool {
	p, ok := s.cfg.Store.(storagePinger)
	if !ok {
		return true // a non-Redis store has no ping — always ready
	}
	return p.Ping(ctx) == nil
}

// ReconcileReferenceIntents resolves the provider's bounded, client-scoped
// ambiguous publication and deletion outcomes against exact durable sessions.
func (s *Service) ReconcileReferenceIntents(ctx context.Context) {
	lifecycle := s.cfg.ReferenceIntents
	if lifecycle == nil {
		return
	}
	intents, err := lifecycle.ListReferenceIntents(ctx, 64)
	if err != nil {
		s.warnReferenceIntentRetention(ctx)
		return
	}
	retained := false
	for _, intent := range intents {
		if intent.BindingID == "" || intent.OperationID == "" || !intent.Ref.Valid() || intent.Principal == nil {
			retained = true
			continue
		}
		sess, loadErr := s.cfg.Store.Load(ctx, intent.BindingID)
		if loadErr != nil {
			if errors.Is(loadErr, port.ErrSessionNotFound) && intent.PendingDelete {
				if err := lifecycle.ConfirmReferenceIntentDelete(ctx, intent); err != nil {
					retained = true
				}
			} else {
				// A missing pending create may have been published by another replica
				// after this read. It is never safe to abort or TTL-collect it here.
				retained = true
			}
			continue
		}
		matching := sess != nil && sess.ID == intent.BindingID && sess.EnvironmentRef == intent.Ref && sess.Owner != nil && sess.Owner.SameIdentity(intent.Principal)
		if !matching {
			retained = true
			continue
		}
		if intent.PendingDelete {
			// Presence after an earlier ambiguous delete attempt is not proof that the
			// attempt had no effect: a delayed commit may still remove this incarnation.
			// Keep the exact pending intent until absence proves deletion or an explicit
			// retry obtains a deterministic outcome.
			retained = true
			continue
		}
		err = lifecycle.CommitReferenceIntent(ctx, intent)
		if err != nil {
			retained = true
		}
	}
	if retained {
		s.warnReferenceIntentRetention(ctx)
	} else {
		s.referenceIntentWarned.Store(false)
	}
}

func (s *Service) warnReferenceIntentRetention(ctx context.Context) {
	if s.referenceIntentWarned.CompareAndSwap(false, true) {
		s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "execution reference reconciliation retained ambiguous intents")
	}
}

func (s *Service) saveSession(ctx context.Context, sess *session.Session) error {
	return s.cfg.MutationCapability.GuardStore(s.cfg.Store).Save(ctx, sess)
}

func (s *Service) prepareReferenceDelete(ctx context.Context, sess *session.Session) (ReferenceDeleteHandle, error) {
	if sess == nil || s.cfg.ExecutionAccess == nil || !s.cfg.ExecutionAccess.Applies(sess.EnvironmentRef) {
		return nil, nil
	}
	lifecycle, ok := s.cfg.PlacementProvider.(ReferenceLifecycle)
	if !ok {
		return nil, ErrPlacementUnavailable
	}
	return lifecycle.PrepareReferenceDelete(ctx, PlacementSuccessorRequest{Ref: sess.EnvironmentRef, Principal: sess.Owner, SourceBindingID: sess.ID})
}
func (s *Service) cancelReferenceDelete(ctx context.Context, handle ReferenceDeleteHandle) {
	if handle == nil {
		return
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := handle.Cancel(cancelCtx); err != nil {
		s.logPlacementProviderError(ctx, "cancel reference delete", err)
	}
}
func (*Service) confirmReferenceDelete(ctx context.Context, handle ReferenceDeleteHandle) error {
	if handle == nil {
		return nil
	}
	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return handle.Confirm(confirmCtx)
}

func (s *Service) deleteSessionFamily(ctx context.Context, id session.SessionID, store port.PrunableStore) error {
	if !s.mutationLeaseHeld(id) {
		return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	if err := store.Delete(ctx, id); err != nil {
		return err
	}
	s.deleteSessionEvents(ctx, id)
	return nil
}

// deleteSessionEvents removes id's durable events after the store deleted the
// session, through the optional port.EventLogDeleter. It does nothing when no
// event log is configured, when the log is the store itself (its Delete already
// removed the events as a sidecar record), or when the log does not implement
// the interface: such a log keeps its records, as the port documents.
//
// The session record is gone by now, so a failure cannot undo the delete and
// nothing can find the orphaned events again: the failure is logged and the
// delete still succeeds. The call is detached from the request's cancellation so
// a caller that gives up after the store delete does not strand the events.
func (s *Service) deleteSessionEvents(ctx context.Context, id session.SessionID) {
	if s.cfg.EventLog == nil || EventLogDeletedWithSession(s.cfg.Store, s.cfg.EventLog) {
		return
	}
	deleter, ok := s.cfg.EventLog.(port.EventLogDeleter)
	if !ok {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := deleter.DeleteEvents(cleanupCtx, id); err != nil {
		s.cfg.Diagnostics.Log(cleanupCtx, port.LevelWarn, "event log delete after session delete failed; the session's events are left behind",
			"session", string(id), "err", err.Error())
	}
}

// GetSession returns the persisted session under id, or ErrNotFound.
//
// Absence, foreign ownership, and a broken store are deliberately ONE
// caller-visible answer, so a caller cannot probe for another owner's ids. That
// concealment is owed to the CALLER only: an infrastructure failure is logged
// for the operator, because otherwise a storage outage is indistinguishable from
// mass deletion from both sides at once. A genuine not-found is the normal case
// and stays silent.
func (s *Service) GetSession(ctx context.Context, id session.SessionID) (*session.Session, error) {
	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil && !errors.Is(err, port.ErrSessionNotFound) {
		if s.cfg.OwnershipEnforced {
			class := port.ClassifySessionLoadFailure(err)
			// This target-free operator fact must not inherit request trace/baggage:
			// handlers may project context values into the final log record.
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "session load failed", "class", class.String(), "ownership", "enforced")
			if s.cfg.SessionLoadFailureMetric != nil {
				s.cfg.SessionLoadFailureMetric(class)
			}
		} else {
			s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "session load failed; reported to the caller as absent",
				"session", string(id), "err", err.Error())
		}
	}
	if err != nil || s.authorizeSession(ctx, sess) != nil {
		if s.cfg.OwnershipEnforced {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	// The session ID is an opaque handle, so repairing malformed bytes here would
	// silently turn one persisted identity into another before protobuf mapping.
	if !utf8.ValidString(string(sess.ID)) {
		return nil, fmt.Errorf("%w: persisted session has an invalid UTF-8 id", ErrInternal)
	}
	return sess, nil
}

// WithAuthorizedSession serializes a caller-owned side effect with session run
// entry. It performs an ownership-only preflight before taking caller-selected
// coordination, then reloads and reauthorizes under runEntryMu immediately
// before effect. The callback must not call another operation that locks the
// same session id.
func (s *Service) WithAuthorizedSession(ctx context.Context, id session.SessionID, effect func(*session.Session) error) (*session.Session, error) {
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := effect(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// CompactSession applies one configured compaction pass to an owned main-chat
// session at a turn boundary. caller is the verified transport principal; it is
// bound to ctx only when the context has no principal, and a mismatch is rejected.
// The operation is serialized against run entry and cross-process mutations.
// A successful no-op saves only when the compactor returned accounting; it never
// appends compaction events.
//
//nolint:gocyclo // explicit authorization, state, liveness, lease, and persistence gates stay ordered.
func (s *Service) CompactSession(ctx context.Context, id session.SessionID, caller *session.Principal) (agent.ManualCompactionResult, error) {
	contextCaller := session.PrincipalFromContext(ctx)
	if caller != nil && contextCaller != nil && !caller.SameIdentity(contextCaller) {
		return agent.ManualCompactionResult{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if caller != nil && contextCaller == nil {
		ctx = session.WithPrincipal(ctx, caller)
	}
	if isDelegationChildSessionID(id) {
		return agent.ManualCompactionResult{}, fmt.Errorf("%w: delegation-child sessions cannot be compacted directly", ErrFailedPrecondition)
	}
	absent, err := s.managementOwnershipPreflight(ctx, id, false)
	if err != nil {
		return agent.ManualCompactionResult{}, err
	}
	if absent {
		return agent.ManualCompactionResult{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}

	unlock := s.runEntryMu.lock(id)
	defer unlock()
	sess, _, err := s.managementTarget(ctx, id, false)
	if err != nil {
		return agent.ManualCompactionResult{}, err
	}
	if err := admitRunPurpose(sess, runPurposeChat); err != nil {
		return agent.ManualCompactionResult{}, err
	}
	if err := s.validatePersistedWorkspace(sess); err != nil {
		return agent.ManualCompactionResult{}, err
	}

	release, err := s.acquireMutationLease(ctx, id)
	if err != nil {
		return agent.ManualCompactionResult{}, err
	}
	defer release()
	compactCtx, stopCompact, leaseHeld := s.mutationLeaseContext(ctx, id)
	defer stopCompact()
	operationRelease := func() {}
	if s.cfg.OperationPin != nil {
		compactCtx, operationRelease, err = s.cfg.OperationPin(compactCtx)
		if err != nil {
			return agent.ManualCompactionResult{}, err
		}
		if operationRelease == nil {
			operationRelease = func() {}
		}
	}
	defer operationRelease()
	sess, _, err = s.managementTarget(ctx, id, false)
	if err != nil {
		return agent.ManualCompactionResult{}, err
	}
	if err := admitRunPurpose(sess, runPurposeChat); err != nil {
		return agent.ManualCompactionResult{}, err
	}
	eng, _, _, err := s.engineAndEnvironmentFor(compactCtx, sess)
	if err != nil {
		return agent.ManualCompactionResult{}, err
	}
	beforeUsage := sess.UsageFor(session.UsageKindCompaction)
	result, compactErr := eng.CompactSession(compactCtx, sess)
	usageChanged := sess.UsageFor(session.UsageKindCompaction) != beforeUsage
	if compactErr != nil || !result.Changed {
		if usageChanged {
			if !leaseHeld() {
				return agent.ManualCompactionResult{}, fmt.Errorf("%w: session lease was lost during compaction", ErrSessionLeasedElsewhere)
			}
			if saveErr := s.saveSession(compactCtx, sess); saveErr != nil {
				return agent.ManualCompactionResult{}, fmt.Errorf("%w: persist compaction usage: %v", ErrInternal, saveErr)
			}
		}
		return result, compactErr
	}
	// The storage port has no lease-token CAS, so this is not fencing: it is the
	// narrowest available pre-save loss check. Cancellation also lets a cooperative
	// long-running compactor stop as soon as the renewer declares loss.
	if !leaseHeld() {
		return agent.ManualCompactionResult{}, fmt.Errorf("%w: session lease was lost during compaction", ErrSessionLeasedElsewhere)
	}
	if err := s.saveSession(compactCtx, sess); err != nil {
		return agent.ManualCompactionResult{}, fmt.Errorf("%w: persist compacted session: %v", ErrInternal, err)
	}

	appendCtx := context.WithoutCancel(ctx)
	events := []session.Event{
		{Type: session.EvCompaction, Text: result.Summary},
		{Type: session.EvCompactionArchive, CompactionArchive: &session.CompactionArchivePayload{Replaced: result.Archive}},
	}
	for _, ev := range events {
		if err := s.appendEvent(appendCtx, id, ev); err != nil {
			s.cfg.Diagnostics.Log(appendCtx, port.LevelWarn, "manual compaction event append failed; compacted snapshot remains committed", "session", string(id), "event", string(ev.Type), "error", err)
		}
	}
	return result, nil
}

// RenameSession applies an explicit operator title change to an owned main
// session. Authorization, kind/state/liveness checks, and lease acquisition are
// serialized under the same per-session mutex used by prompt starts.
func (s *Service) RenameSession(ctx context.Context, id session.SessionID, title string) (*session.Session, error) {
	absent, err := s.managementOwnershipPreflight(ctx, id, false)
	if err != nil {
		return nil, err
	}
	if absent {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	_, absent, err = s.managementTarget(ctx, id, false)
	if err != nil {
		return nil, err
	}
	if absent {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	release, err := s.acquireMutationLease(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	sess, absent, err := s.managementTarget(ctx, id, false)
	if err != nil {
		return nil, err
	}
	if absent {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if err := sess.RenameTitle(title); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return nil, fmt.Errorf("%w: rename session: %v", ErrInternal, err)
	}
	s.publishTitle(context.WithoutCancel(ctx), sess)
	return sess, nil
}

// DeleteSession physically removes an owned main session and all store-managed
// sidecars, then the session's events from a separate event log that implements
// port.EventLogDeleter (a failure there is logged, not returned). Absence and
// foreign ownership are both idempotent success, preventing deletion from
// becoming an ownership oracle. Infrastructure failures remain loud.
func (s *Service) DeleteSession(ctx context.Context, id session.SessionID) error {
	absent, err := s.managementOwnershipPreflight(ctx, id, true)
	if err != nil || absent {
		return err
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	_, absent, err = s.managementTargetAwaitingDrain(ctx, id, true)
	if err != nil || absent {
		return err
	}
	prunable, ok := s.cfg.Store.(port.PrunableStore)
	if !ok {
		return ErrSessionDeleteUnsupported
	}
	release, err := s.acquireMutationLease(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	sess, absent, err := s.managementTargetAwaitingDrain(ctx, id, true)
	if err != nil || absent {
		return err
	}
	referenceDelete, err := s.prepareReferenceDelete(ctx, sess)
	if err != nil {
		return err
	}
	unlockBroker := s.brokerMu.lock(id)
	defer unlockBroker()
	if err := s.deleteSessionFamily(ctx, sess.ID, prunable); err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			// Another path deleted the record and recorded why; this one
			// only closes the broker session (sessionRecordGone).
			s.closeIdentityBrokerSession(ctx, sess)
			if confirmErr := s.confirmReferenceDelete(ctx, referenceDelete); confirmErr != nil {
				return fmt.Errorf("%w: confirm deleted session reference: %v", ErrInternal, confirmErr)
			}
			// The durable record is already gone: still attempt broker cleanup
			// (best-effort) before reporting success, so a locally-retained
			// broker handle is never orphaned by an already-completed delete.
			if brokerErr := s.deleteBrokerSessionLocked(ctx, id); brokerErr != nil {
				s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "broker cleanup after already-deleted session failed",
					"session", string(id), "err", brokerErr.Error())
			}
			s.closeSessionLocal(id)
			return nil
		}
		if errors.Is(err, port.ErrPruneUnsupported) {
			return ErrSessionDeleteUnsupported
		}
		return fmt.Errorf("%w: delete session: %v", ErrInternal, err)
	}
	// The durable record is gone, so close the identity broker session before
	// confirming the reference: a failed confirmation returns, and a retry finds
	// the record absent and never reaches the cleanup below.
	s.sessionRecordGone(ctx, sess, DeletionOwner, "")
	if err := s.confirmReferenceDelete(ctx, referenceDelete); err != nil {
		return fmt.Errorf("%w: session deleted but reference confirmation must be retried", ErrInternal)
	}
	// The durable record is gone; broker cleanup is now best-effort. Reordered
	// deliberately (I-8): deleting broker state FIRST left an unrecoverable
	// partial-deletion window if the durable delete then failed — the snapshot
	// would survive pointing at broker state that no longer exists. Broker
	// state is process-local, so an orphaned entry here is a bounded leak, the
	// strictly safer failure direction.
	if err := s.deleteBrokerSessionLocked(ctx, id); err != nil {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "broker cleanup after session delete failed",
			"session", string(id), "err", err.Error())
	}
	s.closeSessionLocal(id)
	return nil
}

var (
	errRetentionCandidateActive  = fmt.Errorf("%w: retention candidate is active", ErrFailedPrecondition)
	errRetentionCandidateChanged = fmt.Errorf("%w: retention candidate changed", ErrFailedPrecondition)
)

// DeleteSessionForRetentionCandidate removes one exact planner candidate while
// keeping the mandatory maintenance/run-entry lease exclusions held through the
// backend's atomic final metadata comparison and family deletion. Automatic and
// manual retention intentionally use the same exclusion posture. reason is the
// limit the planner selected the candidate by (sessionretention.ReasonAge or
// ReasonCap); the deletion's audit record names it.
func (s *Service) DeleteSessionForRetentionCandidate(ctx context.Context, candidate port.SessionDiscoveryMeta, reason string) error {
	unlock := s.runEntryMu.lock(candidate.ID)
	defer unlock()
	deleter, ok := s.cfg.Store.(port.ConditionalPrunableStore)
	if !ok {
		return ErrSessionDeleteUnsupported
	}
	if s.IsLive(candidate.ID) {
		return errRetentionCandidateActive
	}
	release, err := s.acquireMaintenanceMutationLease(ctx, candidate.ID)
	if err != nil {
		return err
	}
	defer release()
	if s.IsLive(candidate.ID) {
		return errRetentionCandidateActive
	}
	sess, err := s.cfg.Store.Load(ctx, candidate.ID)
	if err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			return errRetentionCandidateChanged
		}
		return fmt.Errorf("%w: load retention candidate: %v", ErrInternal, err)
	}
	if !retentionCandidateMatches(sess, candidate) {
		return errRetentionCandidateChanged
	}
	referenceDelete, err := s.prepareReferenceDelete(ctx, sess)
	if err != nil {
		return err
	}
	unlockBroker := s.brokerMu.lock(candidate.ID)
	defer unlockBroker()
	if !s.mutationLeaseHeld(candidate.ID) {
		return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, candidate.ID)
	}
	deleted, err := deleter.DeleteSessionIfUnchanged(ctx, candidate)
	if err != nil {
		if errors.Is(err, port.ErrPruneUnsupported) {
			return ErrSessionDeleteUnsupported
		}
		return fmt.Errorf("%w: delete retention candidate: %v", ErrInternal, err)
	}
	if !deleted {
		s.cancelReferenceDelete(ctx, referenceDelete)
		return errRetentionCandidateChanged
	}
	s.deleteSessionEvents(ctx, candidate.ID)
	// The durable record is gone, so close the identity broker session before
	// confirming the reference: a failed confirmation returns, and a retry finds
	// the record absent and never reaches the cleanup below.
	s.sessionRecordGone(ctx, sess, DeletionRetention, reason)
	if err := s.confirmReferenceDelete(ctx, referenceDelete); err != nil {
		return fmt.Errorf("%w: retention deleted session but reference confirmation must be retried", ErrInternal)
	}
	// The durable record is gone; broker cleanup is now best-effort (I-8: see
	// deleteBrokerSessionLocked's doc comment for the ordering rationale).
	if err := s.deleteBrokerSessionLocked(ctx, candidate.ID); err != nil {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "broker cleanup after retention delete failed",
			"session", string(candidate.ID), "err", err.Error())
	}
	s.closeSessionLocal(candidate.ID)
	return nil
}

func retentionCandidateMatches(sess *session.Session, candidate port.SessionDiscoveryMeta) bool {
	if sess == nil {
		return false
	}
	ownerMatches := candidate.Owner == nil && sess.Owner == nil || candidate.Owner != nil && candidate.Owner.SameIdentity(sess.Owner)
	return sess.ID == candidate.ID && ownerMatches && sess.Kind == candidate.Kind && sess.State == candidate.State &&
		sess.State != session.StateRunning && sess.State != session.StateAwaiting && sess.State != session.StateAuthorizing && sess.Kind != session.SessionKindUnknown &&
		session.ValidateSessionMetadata(sess.Kind, sess.Relationship) == nil
}

// DeleteSessionForRetention removes one session selected by the composition-owned
// automatic-retention policy. Unlike DeleteSession it is not restricted to main
// chats, but it still serializes against run entry, acquires the cross-process
// mutation lease, and revalidates durable taxonomy and lifecycle after acquiring
// that lease. It is an internal composition callback, never a wire operation.
//
//nolint:gocyclo // Retention keeps lease, taxonomy, reference intent, and deletion in one transaction.
func (s *Service) DeleteSessionForRetention(ctx context.Context, id session.SessionID) error {
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	prunable, ok := s.cfg.Store.(port.PrunableStore)
	if !ok {
		return ErrSessionDeleteUnsupported
	}
	release, err := s.acquireMutationLease(ctx, id)
	if err != nil {
		return err
	}
	defer release()

	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			return nil
		}
		return fmt.Errorf("%w: load retention candidate: %v", ErrInternal, err)
	}
	if sess == nil || sess.ID != id {
		return fmt.Errorf("%w: retention candidate identity mismatch", ErrInternal)
	}
	if err := session.ValidateSessionMetadata(sess.Kind, sess.Relationship); err != nil ||
		sess.Kind == session.SessionKindUnknown || sess.Kind == session.SessionKindMain && hasLegacyNonChatPrefix(id) {
		return fmt.Errorf("%w: retention candidate has no valid durable taxonomy", ErrFailedPrecondition)
	}
	if sess.State == session.StateRunning || sess.State == session.StateAwaiting || sess.State == session.StateAuthorizing || s.IsLive(id) {
		return fmt.Errorf("%w: retention candidate is active or awaiting approval", ErrFailedPrecondition)
	}
	referenceDelete, err := s.prepareReferenceDelete(ctx, sess)
	if err != nil {
		return err
	}
	unlockBroker := s.brokerMu.lock(id)
	defer unlockBroker()
	if err := s.deleteSessionFamily(ctx, id, prunable); err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			// Another path deleted the record and recorded why; this one
			// only closes the broker session (sessionRecordGone).
			s.closeIdentityBrokerSession(ctx, sess)
			if confirmErr := s.confirmReferenceDelete(ctx, referenceDelete); confirmErr != nil {
				return fmt.Errorf("%w: confirm deleted retention reference: %v", ErrInternal, confirmErr)
			}
			if brokerErr := s.deleteBrokerSessionLocked(ctx, id); brokerErr != nil {
				s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "broker cleanup after already-deleted retention candidate failed",
					"session", string(id), "err", brokerErr.Error())
			}
			s.closeSessionLocal(id)
			return nil
		}
		if errors.Is(err, port.ErrPruneUnsupported) {
			return ErrSessionDeleteUnsupported
		}
		return fmt.Errorf("%w: delete retention candidate: %v", ErrInternal, err)
	}
	// The durable record is gone, so close the identity broker session before
	// confirming the reference: a failed confirmation returns, and a retry finds
	// the record absent and never reaches the cleanup below.
	s.sessionRecordGone(ctx, sess, DeletionRetention, "")
	if err := s.confirmReferenceDelete(ctx, referenceDelete); err != nil {
		return fmt.Errorf("%w: retention deleted session but reference confirmation must be retried", ErrInternal)
	}
	// The durable record is gone; broker cleanup is now best-effort (I-8: see
	// deleteBrokerSessionLocked's doc comment for the ordering rationale).
	if err := s.deleteBrokerSessionLocked(ctx, id); err != nil {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "broker cleanup after retention delete failed",
			"session", string(id), "err", err.Error())
	}
	s.closeSessionLocal(id)
	return nil
}

func (s *Service) logManagementLoadFailure(ctx context.Context, id session.SessionID, err error) {
	if s.cfg.OwnershipEnforced {
		class := port.ClassifySessionLoadFailure(err)
		s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "management session load failed", "class", class.String(), "ownership", "enforced")
		if s.cfg.SessionLoadFailureMetric != nil {
			s.cfg.SessionLoadFailureMetric(class)
		}
		return
	}
	s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "management session load failed", "session", string(id), "err", err.Error())
}

// managementOwnershipPreflight keeps foreign callers out of caller-selected
// per-session coordination. It deliberately checks ownership only and returns no
// aggregate: managementTarget must reload and reauthorize under runEntryMu before
// any mutation. The ownership-disabled compatibility path uses a single
// authoritative load.
func (s *Service) managementOwnershipPreflight(ctx context.Context, id session.SessionID, concealAbsence bool) (bool, error) {
	if !s.cfg.OwnershipEnforced {
		return false, nil
	}
	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			if concealAbsence {
				return true, nil
			}
			return false, fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		s.logManagementLoadFailure(ctx, id, err)
		return false, fmt.Errorf("%w: session could not be loaded", ErrInternal)
	}
	if sess == nil || sess.ID != id || s.authorizeSession(ctx, sess) != nil {
		if concealAbsence {
			return true, nil
		}
		return false, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return false, nil
}

// managementSession performs the common management authorization and taxonomy
// validation without applying the generic idle-only management gate. The caller
// must hold runEntryMu for id.
func (s *Service) managementSession(ctx context.Context, id session.SessionID, concealAbsence bool) (*session.Session, bool, error) {
	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			if concealAbsence {
				return nil, true, nil
			}
			return nil, false, fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		s.logManagementLoadFailure(ctx, id, err)
		return nil, false, fmt.Errorf("%w: session could not be loaded", ErrInternal)
	}
	if sess == nil || sess.ID != id || s.authorizeSession(ctx, sess) != nil {
		if concealAbsence {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	// Session IDs are opaque handles. Repairing malformed persisted bytes would
	// silently change the identity returned by RenameSession's wire response.
	if !utf8.ValidString(string(sess.ID)) {
		return nil, false, fmt.Errorf("%w: persisted session has an invalid UTF-8 id", ErrInternal)
	}
	if sess.Kind != session.SessionKindMain || hasLegacyNonChatPrefix(id) {
		return nil, false, fmt.Errorf("%w: session is not a main session", ErrFailedPrecondition)
	}
	return sess, false, nil
}

// errSessionActiveOrAwaiting is managementTarget's specific liveness-conflict
// sentinel, distinct from managementSession's other ErrFailedPrecondition
// causes (e.g. "session is not a main session") — callers that want to await
// the same terminal-but-draining grace promotedSteerRun already tolerates
// (see awaitRunDeregister) match on this exact sentinel via errors.Is, never
// the error's rendered text.
var errSessionActiveOrAwaiting = fmt.Errorf("%w: session is active or awaiting approval", ErrFailedPrecondition)

// managementTarget adds the generic idle-only eligibility gate used by
// management operations other than ClearSession. The caller must hold
// runEntryMu for id.
func (s *Service) managementTarget(ctx context.Context, id session.SessionID, concealAbsence bool) (*session.Session, bool, error) {
	sess, absent, err := s.managementSession(ctx, id, concealAbsence)
	if err != nil || absent {
		return nil, absent, err
	}
	if sess.State == session.StateRunning || sess.State == session.StateAwaiting || sess.State == session.StateAuthorizing || s.IsLive(id) {
		return nil, false, errSessionActiveOrAwaiting
	}
	return sess, false, nil
}

// managementTargetAwaitingDrain wraps managementTarget with the same
// terminal-but-still-draining tolerance promotedSteerRun already gives steer
// promotion (see awaitRunDeregister): a run's liveness registration
// deliberately outlives its terminal event by design (the relay needs to
// finish draining), so a caller that reacts to a terminal result the instant
// it observes one — any SDK client calling DeleteSession right after
// run.result() resolves, for example — can otherwise lose this race against
// managementTarget's single immediate IsLive check even though the session's
// durable state is already correctly terminal (terminateComplete saves
// before it emits). On the specific errSessionActiveOrAwaiting conflict,
// await the registry clearing (bounded by steerPromoteGrace) and retry once;
// any other error, or a conflict that does not clear within the grace, is
// surfaced unchanged — a genuinely in-flight session is not delayed beyond
// the same bound the existing steer-promotion path already accepts. The
// caller must hold runEntryMu for id, matching managementTarget's contract.
func (s *Service) managementTargetAwaitingDrain(ctx context.Context, id session.SessionID, concealAbsence bool) (*session.Session, bool, error) {
	sess, absent, err := s.managementTarget(ctx, id, concealAbsence)
	if !errors.Is(err, errSessionActiveOrAwaiting) {
		return sess, absent, err
	}
	if !s.awaitRunDeregister(ctx, id, steerPromoteGrace) {
		return nil, false, err
	}
	return s.managementTarget(ctx, id, concealAbsence)
}

// SetMode changes the permission posture of the session under id and persists
// the change, returning the updated session. It is the out-of-band mode-switch
// seam (ACP session/set_mode). It applies to the LIVE session when a run is
// registered (so the change takes effect immediately for an idle-between-prompts
// session held in the registry) and otherwise to the stored snapshot.
//
// It returns ErrNotFound for an unknown session, ErrInvalidArgument for an empty
// mode, and propagates session.ErrIllegalTransition (wrapped as ErrInvalidArgument)
// when the session is mid-turn (running/awaiting) — the aggregate refuses a mode
// change while a turn is in flight, so the caller must defer it to the next
// prompt. The one exception is cancelRefusedAwaiting's recovery for a stored
// awaiting session whose mode this server refuses. A change to the mode the
// session already has is a no-op success.
func (s *Service) SetMode(ctx context.Context, id session.SessionID, mode session.PermissionMode) (*session.Session, error) {
	if s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	if mode == "" {
		return nil, fmt.Errorf("%w: mode is required", ErrInvalidArgument)
	}
	if err := s.admitMode(mode); err != nil {
		return nil, err
	}
	// Ownership is established before caller-selected coordination, then
	// revalidated under runEntryMu before and after lease acquisition.
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	release, err := s.acquireMutationLease(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()

	// Prefer the live session the engine drives (if registered) so the change is
	// observed by the same object; otherwise reload the authoritative snapshot
	// after acquiring the lease.
	s.mu.Lock()
	st, live := s.runs[id]
	s.mu.Unlock()

	var sess *session.Session
	if live {
		sess = st.sess
		if err := s.authorizeSession(ctx, sess); err != nil {
			return nil, err
		}
	} else {
		loaded, loadErr := s.GetSession(ctx, id)
		if loadErr != nil {
			return nil, loadErr
		}
		sess = loaded
		if err := s.cancelRefusedAwaiting(sess, mode); err != nil {
			return nil, err
		}
	}

	if sess.AgentDefinitionName != "" {
		// ADR 0353 (AC3.3): an agent-bound session's mode is fixed for its entire
		// lifetime (the bound def's own permissionMode ceiling was already resolved
		// and clamped at create time) — rejected outright, never merely clamped,
		// so the session's mode can never diverge from what its engine was built
		// for. Runtime publication can still trigger a rebuild; that path must
		// refuse a result contradicting the session's fixed configuration.
		return nil, fmt.Errorf("%w: mode is fixed for an agent-bound session %q", ErrInvalidArgument, id)
	}
	if err := sess.SetMode(mode); err != nil {
		// A mid-turn refusal from the aggregate is a client-sequencing error.
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return nil, fmt.Errorf("server: persist session: %w", err)
	}
	return sess, nil
}

// ModelSwitch is the in-place model and reasoning-effort change SetModel
// applies. A nil field keeps the session's current value; a non-nil ModelID
// that points at "" clears the explicit provider/model override back to the
// server's configured default (which must be on the session's own provider);
// a non-nil ReasoningEffort that points at "" clears the effort to the unset
// selector, the same meaning "" has on create.
type ModelSwitch struct {
	// ProviderID, when non-nil and non-empty, must name the session's own
	// provider. It exists so a client that picked a (provider, model) pair fails
	// clearly instead of changing provider by accident. Cannot be non-empty when
	// ModelID points at "".
	ProviderID *string
	// ModelID is the new model on the session's provider, or "" to reset to the
	// server's configured default on the same provider.
	ModelID *string
	// ReasoningEffort is the new effort tier, with the create vocabulary.
	ReasoningEffort *string
}

// SetModel changes an idle session's model and/or reasoning effort in place, on
// the session's own provider. It follows SetMode: ownership first, then the
// run-entry lock and the session mutation lease, then the aggregate's guard.
// The new per-session engine is built for the new selector BEFORE anything is
// saved, so a refusal or a failed build changes nothing durable; the session
// keeps its id, incarnation, history, counters, usage, owner and broker session.
// A provider change is refused: it needs ForkSession, which strips the provider
// state from the history.
//
// The engine is registered before the save, and run entry rebuilds any engine
// whose built selector differs from the session's, so a save that fails after
// the swap leaves a session that still runs on the model it stores.
//
//nolint:gocyclo // Ordered admission, selector resolution, build, and save gates.
func (s *Service) SetModel(ctx context.Context, id session.SessionID, change ModelSwitch) (*session.Session, error) {
	if s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	if change.ModelID == nil && change.ReasoningEffort == nil {
		return nil, fmt.Errorf("%w: model_id or reasoning_effort is required", ErrInvalidArgument)
	}
	if change.ModelID != nil && *change.ModelID != "" && strings.TrimSpace(*change.ModelID) == "" {
		return nil, fmt.Errorf("%w: model_id must not be whitespace", ErrInvalidArgument)
	}
	if s.cfg.SessionEngine == nil {
		return nil, fmt.Errorf("%w: this server builds no per-session engines, so a model cannot be switched in place", ErrFailedPrecondition)
	}
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	// A run that has already published its outcome stays registered until its relay
	// has finished: a client that calls SetModel as soon as it sees the terminal
	// result would otherwise be refused at random. Wait for it to leave, bounded as
	// steer promotion is; a run that is still driving the session is refused below.
	if s.finishedRunStillRegistered(id) {
		s.awaitRunDeregister(ctx, id, steerPromoteGrace)
	}
	release, err := s.acquireMutationLease(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()

	s.mu.Lock()
	st, live := s.runs[id]
	var liveRun *agent.Run
	if live {
		liveRun = st.run
	}
	s.mu.Unlock()
	// A run still driving the session owns its aggregate: the engine goroutine
	// writes sess.State without a lock, so the aggregate is only read once the run
	// has published an outcome (an atomic store ordered after those writes).
	if liveRun != nil && liveRun.Outcome() == agent.RunOutcomeUnknown {
		return nil, fmt.Errorf("%w: session %q has a live run; switch the model between turns", ErrFailedPrecondition, id)
	}
	var sess *session.Session
	if live {
		sess = st.sess
		if err := s.authorizeSession(ctx, sess); err != nil {
			return nil, err
		}
	} else {
		loaded, loadErr := s.GetSession(ctx, id)
		if loadErr != nil {
			return nil, loadErr
		}
		sess = loaded
	}
	if sess.AgentDefinitionName != "" {
		return nil, fmt.Errorf("%w: model is fixed for an agent-bound session %q", ErrInvalidArgument, id)
	}
	switch sess.State {
	case session.StateRunning, session.StateAwaiting, session.StateAuthorizing:
		return nil, fmt.Errorf("%w: session %q is %s; switch the model between turns", ErrFailedPrecondition, id, sess.State)
	}
	if liveRun != nil && liveRun.Outcome() != agent.RunOutcomeAuthorizationPending {
		return nil, fmt.Errorf("%w: session %q has a live run; switch the model between turns", ErrFailedPrecondition, id)
	}

	prior := storedProviderSelector(sess)
	next, err := s.switchedSelector(prior, change)
	if err != nil {
		return nil, err
	}
	if next == prior {
		return sess, nil
	}
	if change.ModelID != nil && next.ModelID != "" && next.ModelID != prior.ModelID {
		if err := s.checkModelKnown(next.ProviderID, next.ModelID); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	_, hasEngine := s.sessionEngines[id]
	s.mu.Unlock()
	if hasEngine {
		if _, err := s.rebuildSessionEngine(ctx, sess, next, profileForSession(sess), sess.Mode); err != nil {
			return nil, err
		}
	} else if _, err := s.rehydrateSessionAs(ctx, sess, next, false); err != nil {
		// No engine is registered here (restart, another replica, an eviction): build
		// the way run entry does, which tolerates a broker binding that cannot match.
		return nil, err
	}
	if err := sess.SetModelSelection(next.ProviderID, next.ModelID, next.ReasoningEffort); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFailedPrecondition, err)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		// Put the labels back; the registered engine is now stale against them and
		// run entry rebuilds it.
		_ = sess.SetModelSelection(prior.ProviderID, prior.ModelID, prior.ReasoningEffort)
		return nil, fmt.Errorf("server: persist session: %w", err)
	}
	return sess, nil
}

// switchedSelector applies change to the session's current selector. A session
// on the server-default provider (empty ProviderID label) is pinned to that
// provider's registry id when its model changes to an explicit model, so the
// stored pair stays unambiguous. An empty ModelID ("") clears both ProviderID
// and ModelID back to the server's configured default, provided the session is
// already on the server's default provider.
func (s *Service) switchedSelector(current ProviderSelector, change ModelSwitch) (ProviderSelector, error) {
	next := current
	provider := current.ProviderID
	if provider == "" {
		provider = s.cfg.DefaultResolvedModel.ProviderID
	}
	if change.ModelID != nil && *change.ModelID == "" {
		if change.ProviderID != nil && *change.ProviderID != "" {
			return ProviderSelector{}, fmt.Errorf("%w: provider_id cannot be set when clearing model_id to the server default", ErrInvalidArgument)
		}
		defaultProvider := s.cfg.DefaultResolvedModel.ProviderID
		if current.ProviderID != "" {
			if defaultProvider == "" {
				return ProviderSelector{}, fmt.Errorf("%w: the server's default provider cannot be determined, so resetting model_id is ambiguous", ErrInvalidArgument)
			}
			if current.ProviderID != defaultProvider {
				return ProviderSelector{}, fmt.Errorf("%w: resetting to server default would change provider from %q to %q; a provider change needs ForkSession", ErrModelResetRequiresFork, current.ProviderID, defaultProvider)
			}
		}
		next.ProviderID, next.ModelID = "", ""
	} else {
		if change.ProviderID != nil && *change.ProviderID != "" && *change.ProviderID != provider {
			return ProviderSelector{}, fmt.Errorf("%w: provider_id %q is not the session's provider %q; a provider change needs ForkSession", ErrInvalidArgument, *change.ProviderID, provider)
		}
		if change.ModelID != nil {
			if provider == "" {
				return ProviderSelector{}, fmt.Errorf("%w: the session's provider cannot be determined, so model_id is ambiguous", ErrInvalidArgument)
			}
			next.ProviderID, next.ModelID = provider, *change.ModelID
		}
	}
	if change.ReasoningEffort != nil {
		next.ReasoningEffort = *change.ReasoningEffort
	}
	return next, nil
}

// checkModelKnown refuses a model the provider's listed inventory does not
// carry. A provider with no listed models at all (no catalogue or discovery to
// judge by) passes through, as it does on create.
func (s *Service) checkModelKnown(providerID, modelID string) error {
	listed := false
	for _, m := range s.currentModels() {
		if m.GetProviderId() != providerID {
			continue
		}
		listed = true
		if m.GetId() == modelID {
			return nil
		}
	}
	if !listed {
		return nil
	}
	return fmt.Errorf("%w: unknown model %q on provider %q", ErrInvalidArgument, modelID, providerID)
}

// admitMode is the single admission check for a caller-requested session mode,
// shared by CreateSession, SetMode, and schedule fires (which create through
// CreateSession). A mode above the server ceiling is refused, and auto requires
// an enforcing guardrails checker with no exemption: unchecked autonomy is yolo.
// admitStoredMode applies the same check to a persisted session at every run
// entry, so a mode admitted under an earlier, looser deployment cannot execute.
func (s *Service) admitMode(mode session.PermissionMode) error {
	return admitModeFor(&s.cfg, mode)
}

func admitModeFor(cfg *Config, mode session.PermissionMode) error {
	if mode.Rank() == 0 {
		return fmt.Errorf("%w: unknown permission mode %q", ErrInvalidArgument, mode)
	}
	if cfg.MaxAllowedMode != "" && !modeWithinCeiling(mode, cfg.MaxAllowedMode) {
		return fmt.Errorf("%w: mode %q exceeds the server ceiling %q; the server must be relaunched with a higher --permission-mode to allow it", ErrInvalidArgument, mode, cfg.MaxAllowedMode)
	}
	if mode == session.ModeAuto && !cfg.EnforcingCheckerConfigured {
		return fmt.Errorf("%w: mode %q requires an enforcing guardrails checker; configure one with --guardrails-model <model> or bind the guardrail model slot, or use yolo for gate-free autonomous operation", ErrInvalidArgument, mode)
	}
	return nil
}

// normalizeDefaultMode defaults an empty DefaultMode to default and runs the
// complete session admission against it, so a service whose default sessions
// could never be created (unknown mode, above the ceiling, or auto without an
// enforcing checker) fails construction instead of every default CreateSession.
func normalizeDefaultMode(cfg *Config) error {
	if cfg.MaxAllowedMode != "" && cfg.MaxAllowedMode.Rank() == 0 {
		return fmt.Errorf("%w: unknown permission-mode ceiling %q", ErrConfig, cfg.MaxAllowedMode)
	}
	if cfg.DefaultMode == "" {
		cfg.DefaultMode = session.ModeDefault
	}
	if err := admitModeFor(cfg, cfg.DefaultMode); err != nil {
		return fmt.Errorf("%w: default mode: %v", ErrConfig, err)
	}
	return nil
}

// AdmittedModes lists, in plan → yolo order, the permission modes this server
// admits for a session right now (the ceiling and the auto checker
// requirement), so a client can offer exactly the modes SetMode will accept.
func (s *Service) AdmittedModes() []session.PermissionMode {
	var out []session.PermissionMode
	for _, mode := range []session.PermissionMode{session.ModePlan, session.ModeDefault, session.ModeAccept, session.ModeAuto, session.ModeYolo} {
		if s.admitMode(mode) == nil {
			out = append(out, mode)
		}
	}
	return out
}

// admitStoredMode re-admits a persisted session's mode against the CURRENT
// ceiling and checker before execution, approval resume, or successor
// publication. A refusal leaves the session and its history untouched; the
// owner can SetMode to an admitted mode and continue. For a session awaiting
// an approval that SetMode must be a downgrade, which cancels the pending turn
// (cancelRefusedAwaiting).
func (s *Service) admitStoredMode(sess *session.Session) error {
	if err := s.admitMode(sess.Mode); err != nil {
		if sess.State == session.StateAwaiting {
			return fmt.Errorf("%w: session %q is in permission mode %q, which this server does not admit (%v), and its pending approval cannot resume in that mode; SetMode to an admitted lower mode cancels the pending turn without running it and lets the session continue", ErrFailedPrecondition, sess.ID, sess.Mode, err)
		}
		if sess.State == session.StateAuthorizing {
			return fmt.Errorf("%w: session %q is in permission mode %q, which this server does not admit (%v), and its pending MCP authorization cannot resume in that mode; completing or cancelling the authorization settles the parked call without running the turn, after which SetMode can switch it to an admitted mode", ErrFailedPrecondition, sess.ID, sess.Mode, err)
		}
		return fmt.Errorf("%w: session %q is in permission mode %q, which this server does not admit (%v); switch it to an admitted mode with SetMode to continue", ErrFailedPrecondition, sess.ID, sess.Mode, err)
	}
	return nil
}

// cancelRefusedAwaiting is the recovery for a stored session parked awaiting
// an approval in a mode this server refuses: admitStoredMode blocks every
// resume, and the aggregate refuses SetMode mid-turn. When the requested mode
// is admitted (the caller checked) and strictly lower than the stored mode, it
// cancels the pending turn without executing anything, so the caller's mode
// change and single save are legal; the next run repairs the history through
// the ordinary interrupt path. Every other awaiting session is left for the
// aggregate's mid-turn refusal. The caller holds runEntryMu and the mutation
// lease, found no live run, and passes the snapshot loaded under that lease.
func (s *Service) cancelRefusedAwaiting(sess *session.Session, mode session.PermissionMode) error {
	if sess.State != session.StateAwaiting || s.admitMode(sess.Mode) == nil || mode.Rank() >= sess.Mode.Rank() {
		return nil
	}
	if err := sess.Cancel(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	return nil
}

// adoptLeasedSession replaces a run entry's pre-lease snapshot with the
// AUTHORITATIVE one once this process holds id's session lease, re-admits its
// mode, and adopts it as the run's aggregate (st.sess). The pre-lease snapshot
// was only a preflight: while this request waited for the lease, a peer may
// have saved the session, e.g. downgraded its mode or cancelled its pending
// turn, and continuing with the stale copy would execute or persist over that
// change. The caller must repeat its entry-specific state, run, and ask checks
// against the returned aggregate before any recovery effect, persistence, or
// execution. Every later replacement of the aggregate re-admits it, and the
// launch fences check the executed aggregate once more.
//
// Without a shared lease it returns sess unchanged: there is no peer writer,
// and every in-process writer of a session (run entry, SetMode, management
// operations) serializes on runEntryMu, which the caller held across the
// pre-lease load.
func (s *Service) adoptLeasedSession(ctx context.Context, id session.SessionID, st *runState, sess *session.Session) (*session.Session, error) {
	if s.cfg.SessionLease == nil {
		return sess, nil
	}
	loaded, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.admitStoredMode(loaded); err != nil {
		return nil, err
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[id] != st || st.cancelling || st.cancelSignaled {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	st.sess = loaded
	st.titleRevision = loaded.TitleRevision
	return loaded, nil
}

// modeWithinCeiling reports whether mode is at or below ceiling in the
// permission-mode ordering: plan < default < accept-edits < auto < yolo.
func modeWithinCeiling(mode, ceiling session.PermissionMode) bool {
	return mode.Rank() <= ceiling.Rank()
}

// LoadSession resumes a previously-persisted session so a subsequent StartRun
// continues it. It loads the latest snapshot from the store and, if the session
// is in a terminal state, REOPENS/INTERRUPTS/RECOVERS it to StateIdle
// (preserving the conversation history) and re-persists, so the next prompt's
// BeginTurn is legal. A cleanly COMPLETED session is reopened via Reopen; a
// CANCELLED session (an interrupted turn) is recovered via Interrupt, which also
// repairs the history (closing out any orphaned tool calls); a FAILED session
// (a transient provider failure) is recovered via Recover, the same history
// repair (issue #51) — recovery makes retry possible, not guaranteed. A session
// already idle is returned unchanged.
//
// It returns ErrNotFound when the store has no snapshot for id (including the
// in-memory store after a process restart, or when no store-dir is configured
// and the id was never created in this process).
func (s *Service) LoadSession(ctx context.Context, id session.SessionID) (*session.Session, error) {
	return s.loadSessionContext(ctx, id, true)
}

// validateCarryover loads a source session (issue #20: model-switch context
// carryover) and returns a ForkSnapshot of its conversation ready to seed a NEW
// session's history, after enforcing the carryover invariants:
//
//   - The source is loaded through the run-entry funnel (loadAndReopen), which
//     recovers a terminal source (completed/cancelled/failed) to idle so a
//     just-finished session is carryover-eligible. A source still StateRunning
//     or StateAwaiting (mid-run) is rejected with ErrFailedPrecondition — the
//     same turn-boundary rule ForkSession enforces, because a snapshot of an
//     in-flight conversation could carry a dangling tool call.
//
// Carryover is ALWAYS allowed across providers: a model switch must never drop
// the conversation. The source's resolved provider is compared to the new
// session's resolved provider (each canonicalised the way the rest of
// createSession treats it: an empty id means the server default provider,
// Config.DefaultResolvedModel.ProviderID):
//
//   - SAME provider → the snapshot is returned VERBATIM
//     (session.ForkSnapshot(src.Conversation)). The provider-private replay
//     blobs (Message.Reasoning, Message.ProviderPhase, each ToolCall.ItemID)
//     replay intact, so the prompt-cache prefix stays warm.
//   - DIFFERENT provider → the snapshot is STRIPPED to a provider-neutral copy
//     via session.StripProviderState(session.ForkSnapshot(src.Conversation)),
//     clearing Reasoning/ProviderPhase/ItemID while preserving text/roles/
//     tool-call IDs/Args/tool results. Both the OpenAI and Anthropic adapters
//     treat an EMPTY blob as "no blob" and omit it on the wire, so a stripped
//     history replays safely to ANY provider; the new session's
//     thinking/reasoning config is derived from the NEW model, not the history.
//
// The snapshot is taken from the LOADED source, NOT a re-load, so the history
// the new session seeds is exactly the history loadAndReopen recovered.
//
// The new session's resolved provider is the caller's newProviderID (the
// ProviderSelector.ProviderID the create request carried, empty for the server
// default). The model is intentionally NOT compared: a model mismatch within a
// provider is the point of the /models picker switch, so a same-provider
// model change is permitted; a cross-provider model change strips and replays.
func (s *Service) validateCarryover(ctx context.Context, srcID session.SessionID, newProviderID string) ([]session.Message, *session.Principal, carriedAuthority, error) {
	src, err := s.loadAndReopen(ctx, srcID)
	if err != nil {
		return nil, nil, carriedAuthority{}, err
	}
	if src.State == session.StateRunning || src.State == session.StateAwaiting || src.State == session.StateAuthorizing {
		return nil, nil, carriedAuthority{}, fmt.Errorf("%w: carryover requires a session at a turn boundary; source %q is %s", ErrFailedPrecondition, srcID, src.State)
	}
	// The SOURCE's owner travels with the carried history:
	// a fork is attributed to whoever owned the session it copied, never to the
	// caller doing the forking — otherwise fork is an ownership-laundering path
	// (copy someone else's session, become its owner). An ownerless source
	// yields an ownerless fork, never a fabricated one.
	srcOwner := src.Owner
	srcAuthority, srcAuthorityBound := src.BoundAuthority()
	brokerKeys, brokerKeysPresent := src.WorkspaceEnrollmentBrokerKeys()
	return s.providerCarryoverSnapshot(src, newProviderID), srcOwner, carriedAuthority{
		authority:         srcAuthority,
		bound:             srcAuthorityBound,
		brokerKeys:        brokerKeys,
		brokerKeysPresent: brokerKeysPresent,
	}, nil
}

func (s *Service) providerCarryoverSnapshot(src *session.Session, newProviderID string) []session.Message {
	defaultProv := s.cfg.DefaultResolvedModel.ProviderID
	srcProv := src.ProviderID
	if srcProv == "" {
		srcProv = defaultProv
	}
	newProv := newProviderID
	if newProv == "" {
		newProv = defaultProv
	}
	snap := session.ForkSnapshot(src.Conversation)
	if srcProv == newProv {
		return snap
	}
	stripped := session.StripProviderState(snap)
	if usesResponsesReplayIDs(newProv) {
		return synthesizeOpenAIItemIDs(stripped)
	}
	return stripped
}

// usesResponsesReplayIDs reports whether a resolved provider replays through
// the stateless OpenAI Responses adapter and therefore requires stable item IDs
// on cross-provider carryover. Keep this classification in one server-layer
// seam: provider IDs are composition-owned strings here, while the server has
// no adapter type to inspect.
func usesResponsesReplayIDs(providerID string) bool {
	switch providerID {
	case "openai", "openrouter", "openai-codex", "toolhive":
		return true
	default:
		return false
	}
}

// synthesizeOpenAIItemIDs synthesises a stable, unique ItemID for every ToolCall
// in the carried history whose ItemID is empty after cross-provider stripping.
// The OpenAI adapter uses ItemID (the provider's "id", e.g. "fc_1") to
// de-duplicate replayed function_call items in store:false stateless replay
// (request.go:353-359). After StripProviderState clears every ItemID, the provider
// auto-assigns sequential fc_N values — which on the second post-carryover turn
// collide with the current response's items → "Duplicate item found with id fc_N"
// HTTP 400. Stable positional ids ("carryover_item_N") keep a retried/re-created
// session deterministic and cannot collide with the provider's fc_ prefix.
//
// A history with no tool calls is returned unchanged. The input slice is
// shallow-copied (the backing array is fresh) so the caller's messages are never
// mutated.
func synthesizeOpenAIItemIDs(messages []session.Message) []session.Message {
	if len(messages) == 0 {
		return messages
	}
	out := make([]session.Message, len(messages))
	n := 0
	for i, m := range messages {
		if len(m.ToolCalls) > 0 {
			calls := make([]session.ToolCall, len(m.ToolCalls))
			for j, c := range m.ToolCalls {
				c.ItemID = fmt.Sprintf("carryover_item_%d", n)
				n++
				calls[j] = c
			}
			m.ToolCalls = calls
		}
		out[i] = m
	}
	return out
}

// maybeReplayApprovals repopulates the learned-rule store from the durable
// EventLog's allow-always verdicts for a loaded session,
// at most once per id per process. It is a no-op when no replay closure is wired
// (no store / replay disabled) or when this id was already replayed in this
// process lifetime. The composition closure owns the EventLog read + the
// askID→ToolCall correlation + the Policy.Learn re-derivation; the Service only
// gates the once-per-id call and supplies the loaded session (whose Conversation
// the correlation walks). Holding the loaded session — not re-loading — keeps the
// correlation reading the SAME history the run will use.
func (s *Service) maybeReplayApprovals(ctx context.Context, sess *session.Session) {
	if s.cfg.ReplayApprovals == nil {
		return
	}
	s.mu.Lock()
	_, done := s.replayedApprovals[sess.ID]
	if !done {
		s.replayedApprovals[sess.ID] = struct{}{}
	}
	s.mu.Unlock()
	if done {
		return
	}
	s.cfg.ReplayApprovals(ctx, sess)
}

// attachLiveInstructions runs only after the caller has authorized the loaded
// aggregate and acquired its run/mutation lease. No storage snapshot carries this
// state; a new Service intentionally rediscovers it. Idle loads borrow an
// existing snapshot without reserving capacity until a run is admitted.
func (s *Service) attachLiveInstructions(sess *session.Session, reserve bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining.Load() {
		return ErrUnavailable
	}
	entry, present := s.instructionSnapshots[sess.ID]
	if present && entry.incarnation != sess.Incarnation() {
		delete(s.instructionSnapshots, sess.ID)
		entry = liveInstructionSnapshot{}
		present = false
	}
	if !present && reserve {
		if len(s.instructionSnapshots) >= s.cfg.MaxSessionEngines {
			return fmt.Errorf("%w: live instruction capacity %d", ErrTooManySessionEngines, s.cfg.MaxSessionEngines)
		}
		s.instructionSnapshots[sess.ID] = liveInstructionSnapshot{incarnation: sess.Incarnation()}
	}
	sess.ReplaceInstructionSnapshot(entry.snapshot)
	return nil
}

// publishLiveInstructionsLocked requires s.mu and an admitted run whose lease
// has not been lost. Copies are detached in both directions by the aggregate API.
func (s *Service) publishLiveInstructionsLocked(sess *session.Session) {
	if sess == nil {
		return
	}
	entry, ok := s.instructionSnapshots[sess.ID]
	if !ok || entry.incarnation != sess.Incarnation() {
		return
	}
	if _, lost := s.lostOwnership[sess.ID]; lost {
		return
	}
	entry.snapshot = sess.InstructionSnapshot()
	s.instructionSnapshots[sess.ID] = entry
}

// loadAndReopen is the shared load + reopen-if-completed / interrupt-if-cancelled
// / recover-if-failed body of LoadSession and LoadSessionWithMCP, factored out so
// the two cannot drift: it loads the latest snapshot, and if the session cleanly
// COMPLETED reopens it to idle (Reopen), or if it was CANCELLED (an interrupted
// turn) recovers it via Interrupt, or if it FAILED (a transient provider failure)
// recovers it via Recover (both repair the history), then re-persists. ErrNotFound
// propagates from GetSession.
func (s *Service) loadAndReopen(ctx context.Context, id session.SessionID) (*session.Session, error) {
	return s.loadSessionContext(ctx, id, false)
}

func (s *Service) loadSessionContext(ctx context.Context, id session.SessionID, activate bool) (*session.Session, error) {
	// Ownership is checked before caller-selected coordination, then revalidated
	// under runEntryMu before and after acquiring the mutation lease.
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	release, err := s.acquireMutationLease(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	// Persisted workspace authority is enforced at the top of reopenLoadedSession.
	sess, err = s.reopenLoadedSession(ctx, sess)
	if err != nil {
		return nil, err
	}
	if err := s.attachLiveInstructions(sess, false); err != nil {
		return nil, err
	}
	if activate && s.cfg.Commands != nil {
		var activateErr error
		if resolver, ok := s.cfg.Commands.(executionWorkspaceCommandSourceResolver); ok {
			activateErr = resolver.ActivateWithExecutionWorkspace(ctx, sess.ID, sess.Owner.Clone(), sess.Profile, s.executionWorkspaceAcquirer(sess.Owner, sess.EnvironmentRef))
		} else {
			activateErr = s.cfg.Commands.Activate(ctx, sess.ID, sess.Owner.Clone(), sess.Profile)
		}
		if activateErr != nil {
			s.logDiscoveryError(ctx, "activate command sources", activateErr)
			return nil, fmt.Errorf("%w: command source activation failed", ErrInternal)
		}
	}
	return sess, nil
}

// validatePersistedWorkspace keeps the run-entry call sites explicit while
// placement reattachment validates the exact persisted EnvironmentRef.
func (*Service) validatePersistedWorkspace(sess *session.Session) error {
	if !sess.EnvironmentRef.Valid() {
		return fmt.Errorf("%w: persisted session %q has no exact placement", ErrFailedPrecondition, sess.ID)
	}
	return nil
}

// validatePersistedSchedulePlacement rejects legacy or cross-scope schedule
// records before claim. Exact reauthorization still happens for every fire.
func (s *Service) validatePersistedSchedulePlacement(spec port.ScheduleSpec) error {
	if !spec.EnvironmentRef.Valid() || spec.PlacementScope == "" {
		return fmt.Errorf("%w: persisted schedule %q has no exact placement", ErrFailedPrecondition, spec.Name)
	}
	if PlacementScope(spec.PlacementScope) != s.schedulePlacementScope() {
		return fmt.Errorf("%w: persisted schedule %q placement scope changed", ErrFailedPrecondition, spec.Name)
	}
	return nil
}

// CanProcessSchedule reports whether a durable schedule is eligible to be
// claimed by this deployment's scheduler. Rejected legacy state is logged before
// the scheduler's claim fence so it cannot revive an off-root filesystem path.
func (s *Service) CanProcessSchedule(sched port.Schedule) bool {
	if err := s.validatePersistedSchedulePlacement(sched.Spec); err != nil {
		s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "scheduler: refusing schedule outside deployment workspace authority", "schedule", sched.Spec.Name, "err", err.Error())
		return false
	}
	return true
}

func (*Service) validateEnvironmentOverride(sess *session.Session, env, authorized tool.Environment) error {
	if env.Workspace() == nil || authorized.Workspace() == nil || env.Ref() != sess.EnvironmentRef ||
		authorized.Ref() != sess.EnvironmentRef || env.Workspace().Root() != authorized.Workspace().Root() {
		return fmt.Errorf("%w: environment override does not match the session's exact placement namespace", ErrFailedPrecondition)
	}
	return nil
}

// reopenLoadedSession applies the existing terminal-state recovery funnel to an
// already-ownership-authorized session. Run entry uses this form so its purpose
// gate can reject a session before recovery mutates or persists it.
//
// It is ALSO the structural choke point for persisted workspace authority:
// every route that recovers a loaded session for use — loadAndReopen,
// startRunContent, ForkSession — passes through here, so validating the persisted
// root at the top means a new recovery route cannot silently skip the check the
// way ForkSession once did. The check is a pure lexical no-op under client-selected
// authority. Two routes still validate earlier on their own: startRunContent (to
// reject before its purpose gate and run-registry cleanup) and resumeFromAwaiting
// (which rejects terminal states and so bypasses this funnel entirely).
func (s *Service) reopenLoadedSession(ctx context.Context, sess *session.Session) (*session.Session, error) {
	if err := s.validatePersistedWorkspace(sess); err != nil {
		return nil, err
	}
	id := sess.ID
	// Repopulate the in-memory learned-rule store from the durable EventLog's
	// allow-always verdicts BEFORE the run starts, so a
	// session that allow-always'd a tool before a restart does not re-ask. Done at
	// most once per id per process (a live session learns as it runs; a re-run only
	// re-derives idempotent rules). It reads the LOADED conversation to correlate the
	// verdicts, so it must run after GetSession and before the engine runs.
	s.maybeReplayApprovals(ctx, sess)
	if sess.State == session.StateFailed && sess.FailureMetadata().Disposition == session.RetryDispositionPermanent {
		// Capture the typed disposition BEFORE Recover() clears it. Store the pre-flight advisory so the relay can emit
		// an EvRecoverNotice before the next turn burns a provider call on the
		// same unrecoverable error. Use LoadOrStore so two concurrent loads of
		// the same session (under different surface adapters) still emit exactly
		// ONE notice. Keyed by the session id.
		s.recoverNotices.LoadOrStore(id, recoverNoticeText)
	}
	if err := s.repairTerminalState(ctx, sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// repairTerminalState is the recover-if-terminal arm shared by loadAndReopen
// (the run-entry funnel) and StartRunContent's post-drain-grace re-repair:
// completed → Reopen, cancelled → Interrupt, failed →
// Recover (each history-repaired), persisted, so the matching Run never drives
// an illegal RecordUserPrompt-from-terminal. Awaiting, idle, and running are
// deliberate no-ops: awaiting is the preserved resume point (repairing
// it would clear its still-resolvable PendingAsk); idle is the target state;
// running is repaired ONLY by StartRunContent's crash-orphan Abandon arm, AFTER
// it holds the real lock/lease (issue #475) — never here.
func (s *Service) repairTerminalState(ctx context.Context, sess *session.Session) error {
	switch sess.State {
	case session.StateCompleted:
		if rerr := sess.Reopen(); rerr != nil {
			return fmt.Errorf("server: reopen session: %w", rerr)
		}
		if serr := s.saveSession(ctx, sess); serr != nil {
			return fmt.Errorf("server: persist reopened session: %w", serr)
		}
	case session.StateCancelled:
		if rerr := sess.Interrupt(); rerr != nil {
			return fmt.Errorf("server: interrupt session: %w", rerr)
		}
		if serr := s.saveSession(ctx, sess); serr != nil {
			return fmt.Errorf("server: persist interrupted session: %w", serr)
		}
	case session.StateFailed:
		if rerr := sess.Recover(); rerr != nil {
			return fmt.Errorf("server: recover session: %w", rerr)
		}
		if serr := s.saveSession(ctx, sess); serr != nil {
			return fmt.Errorf("server: persist recovered session: %w", serr)
		}
	}
	return nil
}

// RecoverNotice returns the pre-flight advisory message for session id when
// the last loadAndReopen recovered a PERMANENTLY-failed session. It returns ""
// when there is no pending notice (the common case: a freshly-created session, a
// transient failure, or a follow-up prompt on the same recovered session). Each
// notice is consumed on the first call — a subsequent call for the same id
// returns "" — so the advisory is emitted ONCE per recovery and never repeats.
//
// It is called by the relay adapters (gRPC Converse, HTTP relayRunSSE) right
// after StartRunContent to inject an EvRecoverNotice synthetic event BEFORE
// the main event loop, so the client sees the warning before the provider call
// burns tokens on the same unrecoverable error.
func (s *Service) RecoverNotice(id session.SessionID) string {
	v, ok := s.recoverNotices.LoadAndDelete(id)
	if !ok {
		return ""
	}
	return v.(string)
}

// LoadSessionWithMCP resumes a previously-persisted session AND re-mounts the
// client-provided streaming-HTTP MCP servers (specs) for the lifetime of that
// session, via a PER-SESSION engine. It is the ACP session/load entry for an editor
// that re-supplies mcpServers on resume — the symmetric sibling of
// CreateSessionWithMCP (session/new).
//
//   - With NO specs it delegates to LoadSession: the resumed session uses the SHARED
//     engine, with zero per-session overhead and no registry entry.
//   - With specs it REQUIRES Config.SessionEngine (else ErrInvalidArgument: "client
//     MCP not supported"); it loads + reopens-if-completed FIRST (so an unknown id
//     fails fast — ErrNotFound — without a wasted MCP connect), then builds the
//     per-session engine via that factory and, on success, registers it under the
//     session id so StartRun routes the session's runs to it. A factory error is
//     returned as-is (the caller maps it).
//
// The per-session engine's MCP manager is torn down by CloseSession (editor
// disconnect) or by the Service's Close.
func (s *Service) LoadSessionWithMCP(ctx context.Context, id session.SessionID, specs []MCPServerSpec) (*session.Session, error) {
	if len(specs) == 0 {
		return s.LoadSession(ctx, id)
	}
	if s.cfg.SessionEngine == nil {
		return nil, fmt.Errorf("%w: client MCP not supported (no per-session engine configured)", ErrInvalidArgument)
	}
	// Load + reopen-if-completed BEFORE building the engine, so an unknown id fails
	// fast (ErrNotFound) without a wasted MCP connect. The reopen's Store.Save runs
	// here too.
	sess, err := s.loadSessionContext(ctx, id, true)
	if err != nil {
		return nil, err
	}
	if sess.AgentDefinitionName != "" {
		// ADR 0353 (AC3.5): the bound def's own resolved mcpServers: is the
		// exclusive MCP scope for an agent-bound session (mirroring the create-time
		// AC1.2 guard) — client-supplied MCP servers on resume are rejected
		// outright rather than mounted alongside or instead of it.
		return nil, fmt.Errorf("%w: client-supplied MCP servers are not supported for an agent-bound session %q", ErrInvalidArgument, id)
	}
	// Re-mount client MCP on resume, re-deriving provider/model and profile from
	// persisted server-owned labels. EnvironmentRef is the sole placement identity;
	// privateWorkspace exactly reattaches it and never infers authority from a path.
	sel := storedProviderSelector(sess)
	profile := profileForSession(sess)
	// The exact persisted placement is the session's base namespace: the rebuilt
	// engine's child permission resolver pins to that reattached root. The MODE is
	// loaded session's persisted Mode, so a session loaded into plan
	// mode mounts the plan model; builtForMode is stamped from the result so a later
	// in-process mode switch on this reloaded session triggers the CASE 1 rebuild.
	workspace, err := s.privateGovernanceRoot(ctx, sess)
	if err != nil {
		return nil, err
	}
	res, err := s.callSessionEngine(ctx, sess.ID, sess.Owner.Clone(), s.executionWorkspaceAcquirer(sess.Owner, sess.EnvironmentRef), sel, specs, profile, workspace, sess.Mode, nil, nil)
	if err != nil {
		// The session was loaded + (if needed) reopened and re-persisted, but the
		// per-session engine could not be built. We deliberately do NOT roll that
		// back: the session is now just an idle session with no per-session engine —
		// exactly a no-MCP load — which is acceptable, so there is no closeFn cleanup
		// branch here (the asymmetry from CreateSessionWithMCP, where a persist
		// failure tears the freshly-built engine down).
		return nil, err
	}
	if priorBrokerKeys, present := sess.WorkspaceEnrollmentBrokerKeys(); present {
		if key, overlaps := workspaceEnrollmentRegistrationOverlap(priorBrokerKeys, sess.Authority.CapabilitySet.Tools, res.NonBrokerRegistrationKeys); overlaps {
			if res.Close != nil {
				_ = res.Close()
			}
			return nil, &WorkspaceEnrollmentCollisionError{Key: key}
		}
	}
	s.mu.Lock()
	// Re-load leak guard: if a per-session engine is already registered for this id
	// (e.g. a re-load of the same session on the same connection), close the prior
	// one before replacing it so its MCP manager is not orphaned.
	if prior, ok := s.sessionEngines[id]; ok && prior.close != nil {
		_ = prior.close()
	}
	s.sessionEngines[id] = &sessionEngine{
		engine:                   res.Engine,
		caps:                     res.Capabilities,
		providerID:               res.ProviderID,
		modelID:                  res.ModelID,
		reasoningEffort:          res.ReasoningEffort,
		requestedReasoningEffort: res.RequestedReasoningEffort,
		builtForMode:             res.BuiltForMode,
		builtFor:                 &sel,
		runtimeRevision:          res.RuntimeRevision,
		close:                    res.Close,
		lastUsed:                 s.cfg.Now(),
	}
	if profile == ProfileNoFS && (s.placementBinder == nil || !sess.EnvironmentRef.Valid()) {
		// A no-fs session's environment override is re-registered with the engine
		// under the same lock (the create-time discipline), so StartRun never
		// consults the shared factory with the empty root. It is a complete
		// shell-less Environment with an honest nofs ref.
		s.sessionEnvironments[id] = tool.MustEnvironment(sess.EnvironmentRef, nofs.New(), memledger.New(), nil)
	}
	s.clientMCPSpecs[id] = append([]MCPServerSpec(nil), specs...)
	s.mu.Unlock()
	return sess, nil
}

// StartRun loads the session, builds its workspace, starts a run on the shared
// engine and registers the *agent.Run so Approve/Cancel can reach it. The
// caller is responsible for draining run.Events() AND, once the channel closes,
// for calling FinishRun(id, run) to remove the run from the registry (each wire
// adapter `defer`s FinishRun after the drain — see grpc.go/http.go/the ACP
// adapter). It returns ErrNotFound if the session does not exist.
func (s *Service) StartRun(ctx context.Context, id session.SessionID, text string) (*agent.Run, error) {
	return s.StartRunContent(ctx, id, text, nil)
}

// StartRunContent is the multimodal sibling of StartRun: it starts a run with a
// prompt carrying flattened text PLUS non-text media parts (image/audio). text
// may be "" when parts carries the content; at least one of text/parts must be
// non-empty (else ErrInvalidArgument). StartRun delegates here with nil parts.
// The media passes through to the engine untouched — command expansion and the
// UserPromptSubmit hook operate on the TEXT only (see Engine.Run). All
// other behaviour (workspace/engine selection, registration, drain contract) is
// identical to StartRun.
//
// It reopens-if-completed (via loadAndReopen) so a follow-up prompt on a session
// that cleanly finished a prior turn continues it — the in-process multi-turn
// counterpart to the cross-process LoadSession resume path.
// StartRunContent is the public chat-purpose multimodal sibling of StartRun.
// Only explicitly-stamped main sessions are admitted; delegation children,
// scheduled sessions, unknown metadata, and every historical child/fire prefix
// fail closed. The trusted scheduler uses StartScheduledRunContent instead.
func (s *Service) StartRunContent(ctx context.Context, id session.SessionID, text string, parts []session.Content) (*agent.Run, error) {
	generation := s.captureRunEntryGeneration(id)
	return s.startRunContent(ctx, id, text, parts, runPurposeChat, generation, false, false)
}

// StartInteractiveRunContent starts a public HTTP/gRPC run whose transport can
// present and control browser authorization. Non-interactive adapters must use
// StartRunContent so protected calls fail without parking.
func (s *Service) StartInteractiveRunContent(ctx context.Context, id session.SessionID, text string, parts []session.Content) (*agent.Run, error) {
	generation := s.captureRunEntryGeneration(id)
	return s.startRunContent(ctx, id, text, parts, runPurposeChat, generation, true, false)
}

// StartInteractiveRunContentWithPlanContinuation opts a public run into
// daemon-owned continuation for an exact plan ask. Existing callers retain
// their client-owned proceed path through StartInteractiveRunContent.
func (s *Service) StartInteractiveRunContentWithPlanContinuation(ctx context.Context, id session.SessionID, text string, parts []session.Content) (*agent.Run, error) {
	generation := s.captureRunEntryGeneration(id)
	return s.startRunContent(ctx, id, text, parts, runPurposeChat, generation, true, true)
}

// StartScheduledRunContent is the trusted scheduler-purpose entry. It admits
// explicitly-stamped scheduled sessions and the historical sched-- fallback for
// legacy unknown snapshots. It is intentionally absent from public transports;
// scheduler composition calls it directly.
func (s *Service) StartScheduledRunContent(ctx context.Context, id session.SessionID, text string, parts []session.Content) (*agent.Run, error) {
	generation := s.captureRunEntryGeneration(id)
	return s.startRunContent(ctx, id, text, parts, runPurposeScheduler, generation, false, false)
}

// RetryFailedRun resumes the failed model step from the persisted conversation state
// without submitting another prompt. Live system instructions and operator context are
// resolved again for the retry. The caller owns draining the returned run and calling
// FinishRun, exactly as for StartRunContent. Eligibility is derived exclusively from the
// persisted typed terminal metadata and is consumed only after every fallible setup step
// has succeeded and the recovered idle snapshot has been saved.
func (s *Service) RetryFailedRun(ctx context.Context, id session.SessionID) (*agent.Run, error) {
	generation := s.captureRunEntryGeneration(id)
	return reenterAfterExecutorReplacement(ctx, s, id, func() (*agent.Run, error) {
		return s.retryFailedRun(ctx, id, generation)
	})
}

//nolint:gocyclo // Retry entry keeps preflight, lease, adopted-snapshot gates, and launch in one ordered transaction.
func (s *Service) retryFailedRun(
	ctx context.Context,
	id session.SessionID,
	generation runEntryGeneration,
) (*agent.Run, error) {
	if s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	if s.cfg.OwnershipEnforced {
		if _, err := s.GetSession(ctx, id); err != nil {
			return nil, err
		}
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if err := s.validateRunEntryGeneration(id, generation); err != nil {
		return nil, err
	}

	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.validatePersistedWorkspace(sess); err != nil {
		return nil, err
	}
	if err := admitRunPurpose(sess, runPurposeChat); err != nil {
		return nil, fmt.Errorf("%w: session %q is not eligible for chat retry", ErrFailedStepRetryIneligible, id)
	}
	if err := s.deregisterTerminalRunForEntry(id, sess, ErrFailedStepRetryIneligible); err != nil {
		return nil, err
	}
	if _, err := s.retryEntryEligibility(id, sess); err != nil {
		return nil, err
	}

	st, admissionParent, err := s.beginRunAdmission(ctx, id, sess, false)
	if err != nil {
		return nil, err
	}
	promoted := false
	defer s.cleanupRunAdmission(id, st, &promoted)
	if err := s.acquireLease(admissionParent, id); err != nil {
		return nil, err
	}
	admissionCtx, stopAdmission, leaseHeld := s.mutationLeaseContext(admissionParent, id)
	defer func() {
		if !promoted {
			stopAdmission()
		}
	}()
	ctx = admissionCtx
	if sess, err = s.adoptLeasedSession(ctx, id, st, sess); err != nil {
		return nil, err
	}
	// Repeat the retry gates against the adopted aggregate: a peer may have
	// retried, recovered, or otherwise moved the session on.
	eligibleFailure, err := s.retryEntryEligibility(id, sess)
	if err != nil {
		return nil, err
	}
	engine, env, governanceRoot, err := s.engineAndEnvironmentFor(ctx, sess)
	if err != nil {
		return nil, err
	}
	if err := s.awaitContextWindow(ctx, id); err != nil {
		return nil, err
	}
	// Approval replay reads the still-failed conversation and must complete before
	// preparation clears failed-state metadata.
	s.maybeReplayApprovals(ctx, sess)
	if err := s.prepareFailedStepRetry(ctx, sess, eligibleFailure); err != nil {
		return nil, err
	}

	if !leaseHeld() {
		return nil, fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	env, err = s.acquireExecution(ctx, st, sess, sess.RunID(), env)
	if err != nil {
		return nil, err
	}
	ctx = s.rootedRunContext(ctx, sess, governanceRoot)
	run, err := s.promoteRunAdmission(id, st, stopAdmission, func() *agent.Run {
		return engine.RetryFailedStep(ctx, sess, env)
	})
	if err != nil {
		return nil, err
	}
	promoted = true
	s.startExecutionRenewal(id, st, run)
	return run, nil
}

// retryEntryEligibility is RetryFailedRun's entry gate, run on the preflight
// snapshot and again on the aggregate adopted under the lease. It reports
// whether the session is still in its failed terminal (versus a prepared retry).
func (s *Service) retryEntryEligibility(id session.SessionID, sess *session.Session) (bool, error) {
	if err := s.validatePersistedWorkspace(sess); err != nil {
		return false, err
	}
	if err := admitRunPurpose(sess, runPurposeChat); err != nil {
		return false, fmt.Errorf("%w: session %q is not eligible for chat retry", ErrFailedStepRetryIneligible, id)
	}
	eligibleFailure, err := failedStepRetryEligibility(sess)
	if err != nil {
		return false, fmt.Errorf("%w: session %q: %v", ErrFailedStepRetryIneligible, id, err)
	}
	return eligibleFailure, nil
}

func failedStepRetryEligibility(sess *session.Session) (bool, error) {
	metadata := sess.FailureMetadata()
	pendingMetadata, pending := sess.FailedStepRetryPending()
	failed := sess.State == session.StateFailed && metadata.Disposition == session.RetryDispositionRetryable &&
		(metadata.Progress == session.StreamProgressPrecommit || metadata.Progress == session.StreamProgressVisible)
	prepared := pending && (sess.State == session.StateIdle || sess.State == session.StateRunning) &&
		pendingMetadata.Disposition == session.RetryDispositionRetryable &&
		(pendingMetadata.Progress == session.StreamProgressPrecommit || pendingMetadata.Progress == session.StreamProgressVisible)
	if failed || prepared {
		return failed, nil
	}
	return false, fmt.Errorf("state=%q disposition=%q progress=%q retry_pending=%t", sess.State, metadata.Disposition, metadata.Progress, pending)
}

func (s *Service) prepareFailedStepRetry(ctx context.Context, sess *session.Session, failed bool) error {
	if failed {
		if err := sess.PrepareFailedStepRetry(); err != nil {
			return fmt.Errorf("server: prepare failed-step retry session: %w", err)
		}
	} else if sess.State == session.StateRunning {
		// Lease ownership and runEntryMu prove a persisted running retry is orphaned.
		if err := sess.Abandon(); err != nil {
			return fmt.Errorf("server: abandon crashed failed-step retry: %w", err)
		}
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return fmt.Errorf("server: persist failed-step retry preparation: %w", err)
	}
	return nil
}

type runEntryGeneration uint64

func (s *Service) captureRunEntryGeneration(id session.SessionID) runEntryGeneration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return runEntryGeneration(s.runEntryGenerations[id])
}

// validateRunEntryGeneration must be called while runEntryMu for id is held.
func (s *Service) validateRunEntryGeneration(id session.SessionID, generation runEntryGeneration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.validateRunEntryGenerationLocked(id, generation)
}

func (s *Service) validateRunEntryGenerationLocked(id session.SessionID, generation runEntryGeneration) error {
	if runEntryGeneration(s.runEntryGenerations[id]) != generation {
		return fmt.Errorf("%w: session %q was cleared while the request waited for admission", ErrFailedPrecondition, id)
	}
	return nil
}

type runPurpose uint8

const (
	runPurposeChat runPurpose = iota
	runPurposeScheduler
	scheduleFireSessionPrefix = "sched--"
)

func (s *Service) startRunContent(ctx context.Context, id session.SessionID, text string, parts []session.Content, purpose runPurpose, generation runEntryGeneration, canPresentAuthorization, serverOwnedPlanContinuation bool) (*agent.Run, error) {
	if s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	if text == "" && len(parts) == 0 {
		return nil, fmt.Errorf("%w: prompt text or parts is required", ErrInvalidArgument)
	}
	// With ownership enabled, prove ownership before entering caller-selected
	// per-session coordination. This is only a preflight: the session may change
	// before the lock is acquired, so the aggregate is deliberately discarded and
	// loaded again under the lock. The compatibility path uses a single
	// authoritative load.
	if s.cfg.OwnershipEnforced {
		if _, err := s.GetSession(ctx, id); err != nil {
			return nil, err
		}
	}
	// Serialize the authoritative run-entry transaction, including a fresh load,
	// purpose authorization, and terminal-state recovery. When enabled, the
	// preflight above keeps foreign callers out of this owner-correlated lock; this
	// reload prevents the preflight from becoming a durable grant.
	return reenterAfterExecutorReplacement(ctx, s, id, func() (*agent.Run, error) {
		unlock := s.runEntryMu.lock(id)
		defer unlock()
		return s.startRunContentLocked(
			ctx,
			id,
			text,
			parts,
			purpose,
			generation,
			canPresentAuthorization,
			serverOwnedPlanContinuation,
			nil,
		)
	})
}

// deregisterTerminalRunForEntry removes an old terminal run only after ruling
// out an accepted plan continuation. The caller holds runEntryMu for id. A
// live verdict takes persistMu before reserving, so that lock must span the
// reservation check and removal for both prompt and retry entry.
func (s *Service) deregisterTerminalRunForEntry(id session.SessionID, sess *session.Session, activeRunError error) error {
	s.mu.Lock()
	st := s.runs[id]
	var run *agent.Run
	if st != nil {
		run = st.run
	}
	s.mu.Unlock()
	if run == nil {
		return nil
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	current := s.runs[id] == st && st.run == run
	reserved := current && st.planContinuation != nil
	s.mu.Unlock()
	if reserved {
		return fmt.Errorf("%w: session %q has an accepted plan continuation", ErrFailedPrecondition, id)
	}
	if !current {
		return nil
	}
	if !sess.State.IsTerminal() {
		return fmt.Errorf("%w: session %q already has an active run", activeRunError, id)
	}
	s.deregister(id, run)
	return nil
}

// startRunContentLocked is also used by an accepted plan verdict's terminal
// relay. Holding runEntryMu across old-run removal and fresh-run admission
// prevents a competing prompt from taking the continuation's place.
//
//nolint:gocyclo // Run-entry repair, lease, engine resolve, and launch share one ordered transaction.
func (s *Service) startRunContentLocked(
	ctx context.Context,
	id session.SessionID,
	text string,
	parts []session.Content,
	purpose runPurpose,
	generation runEntryGeneration,
	canPresentAuthorization bool,
	serverOwnedPlanContinuation bool,
	admitAdopted func(*session.Session) error,
) (*agent.Run, error) {
	if err := s.validateRunEntryGeneration(id, generation); err != nil {
		return nil, err
	}
	// Authorize the exact id before revealing whether its metadata or legacy prefix
	// is runnable. Foreign, ownerless-under-enforcement, pruned, and absent ids all
	// remain the same ErrNotFound class.
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	// Validate the persisted root EARLY — before the purpose gate and the run-
	// registry cleanup below — so an off-root session is rejected before any side
	// effect. reopenLoadedSession also enforces this (the shared choke point), so
	// this call is a deliberate earlier gate, not the sole defense.
	if err := s.validatePersistedWorkspace(sess); err != nil {
		return nil, err
	}
	if err := admitRunPurpose(sess, purpose); err != nil {
		return nil, err
	}
	if serverOwnedPlanContinuation && s.cfg.EventLog == nil {
		return nil, ErrNoEventLog
	}
	if _, pending := sess.FailedStepRetryPending(); pending {
		return nil, fmt.Errorf("%w: session %q has a pending failed-step retry", ErrFailedPrecondition, id)
	}
	// A terminal snapshot means the registered run has finished driving but its
	// relay has not yet removed it. Retire only that run, without displacing a
	// continuation reserved by an accepted plan verdict. Native execution claims
	// remain registered until relay drain.
	if err := s.deregisterTerminalRunForEntry(id, sess, ErrFailedPrecondition); err != nil {
		return nil, err
	}
	// NOTE: there is NO prompt-channel scan here. The guardrails
	// approve-once flow is OUT-OF-BAND — a PreToolUse guardrail block surfaces to the
	// human as an ordinary permission ask (Allow once / Allow & don't ask / Deny) and
	// is resolved via Approve(askID, verdict), reusing the existing approval machinery.
	// The session "Allow & don't ask again" waiver is armed IN-LOOP from a genuine
	// human AllowAlways verdict, never from a parsed directive in `text`. This replaces
	// the removed /guardrail-allow prompt directive (no scan, no strip, no
	// near-miss WARN). The `text` param flows straight through.
	// Register a cancellable provisional lifecycle before lease acquisition and
	// engine construction. Drain can now cancel admission even in the gap between
	// acquiring ownership and constructing the run.
	st, admissionParent, err := s.beginRunAdmission(ctx, id, sess, false)
	if err != nil {
		return nil, err
	}
	st.serverOwnedPlanContinuation = serverOwnedPlanContinuation
	// Deferred before the admission cleanup, so it runs after it: the lease stays
	// while the provisional run is registered. ApprovePlan and the gRPC
	// authorization relay take a lease hold before they wait for runEntryMu, so
	// with LeaseReleaseWhenIdle the release goes through the path that respects it.
	giveBackLease := false
	defer func() {
		if s.cfg.LeaseReleaseWhenIdle {
			s.releaseControlLeaseLocked(id, giveBackLease)
		} else if giveBackLease {
			s.releaseLease(id)
		}
	}()
	promoted := false
	defer s.cleanupRunAdmission(id, st, &promoted)
	// Cross-process single-writer gate: take the session lease after runEntryMu and
	// before terminal recovery can mutate or persist the aggregate.
	tookLease, err := s.acquireControlLease(admissionParent, id)
	if err != nil {
		return nil, err
	}
	// Bind every fallible admission step to this exact hold. Renewal loss cancels
	// construction and the final revalidation below prevents provider/tool start.
	admissionCtx, stopAdmission, leaseHeld := s.mutationLeaseContext(admissionParent, id)
	defer func() {
		if !promoted {
			stopAdmission()
		}
	}()
	ctx = admissionCtx
	if sess, err = s.adoptLeasedSession(ctx, id, st, sess); err != nil {
		return nil, err
	}
	if admitAdopted != nil {
		if err := admitAdopted(sess); err != nil {
			return nil, err
		}
	}
	// Repeat the entry gates against the adopted aggregate before recovery can
	// mutate or persist it.
	if err := s.validatePersistedWorkspace(sess); err != nil {
		return nil, err
	}
	if err := admitRunPurpose(sess, purpose); err != nil {
		return nil, err
	}
	if _, pending := sess.FailedStepRetryPending(); pending {
		return nil, fmt.Errorf("%w: session %q has a pending failed-step retry", ErrFailedPrecondition, id)
	}
	// A restored session parked on a tool or plan approval has no registered run,
	// so the active-run gate above does not see it. Refuse the prompt as for a live
	// parked run: launching would record it after the pending tool call, fail the
	// run, and lose the approval. Resolving the ask is what resumes the session, on
	// any replica, so give back a lease taken only to refuse. The check waits for
	// the lease because a prompt answers ErrSessionLeasedElsewhere while another
	// replica holds the session.
	if sess.State == session.StateAwaiting {
		giveBackLease = tookLease
		return nil, fmt.Errorf("%w: session %q has a pending tool or plan approval; resolve it before sending a new prompt", ErrFailedPrecondition, id)
	}
	// Open the identity broker session, converting the request's access token,
	// before the funnel below can save anything: a refused token is answered
	// with a retryable 401 only while the request has changed nothing. The open
	// in engineAndEnvironmentFor then finds it open and presents no token.
	if err := s.openIdentityBrokerSession(ctx, sess); err != nil {
		return nil, err
	}
	// Apply the unchanged reopen/interrupt/recover funnel only after the trusted
	// purpose and ownership gates and lease acquisition. Rejected kinds are never
	// mutated as a side effect of probing.
	sess, err = s.reopenLoadedSession(ctx, sess)
	if err != nil {
		return nil, err
	}
	// Hold the per-session run-entry lock across engine-resolve (which may REBUILD a
	// per-session engine for a mode→model change) + run launch +
	// register. The lock was acquired before loading so the entire run-entry
	// transaction observes one authoritative snapshot.
	// Crash-orphan repair (issue #475): loadAndReopen's switch deliberately does
	// NOT handle StateRunning (see its no-op comment) because repairing it there
	// would run before this process holds the real lease/lock, racing a
	// concurrent caller or rejecting a peer's genuine acquireLease with a trial
	// lease. Here, by contrast, runEntryMu.lock(id) + the real acquireLease above
	// have BOTH already succeeded, so this process holds the actual exclusive
	// right to drive the session — no trial lease, no age-horizon oracle needed:
	// the successful acquire IS the proof.
	//
	// One remaining hazard: runEntryMu only serializes the RUN-ENTRY section, not
	// a run's full lifetime (it is unlocked as soon as this function returns,
	// long before the registered run finishes). The authoritative registry/state
	// check above therefore runs while runEntryMu is held and before reopen/save.
	// Reaching this branch proves the running snapshot has no same-process owner
	// and may be repaired.
	sess, interruptedAuthorization, err := s.interruptRestoredAuthorizationLocked(ctx, sess)
	if err != nil {
		return nil, err
	}
	// The reload replaced the admitted aggregate, so admit it again. An
	// interrupted authorization is refused just below regardless of mode.
	if !interruptedAuthorization {
		if err := s.admitStoredMode(sess); err != nil {
			return nil, err
		}
	}
	// interruptRestoredAuthorizationLocked may reload/replace the aggregate
	// (e.g. to interrupt a restored authorizing session); st.sess was captured
	// by beginRunAdmission above from the PRE-repair load, so it must be kept
	// in sync or Persist/GracefulDrain would observe the stale object.
	st.sess = sess
	// interruptedContinuationOwned is non-nil only on the interruptedAuthorization
	// branch below; the flag it points to starts false and must flip true at the
	// exact moment a real Engine.Run takes ownership (BeginRun below), or the
	// deferred repair stays armed for every return in between.
	var interruptedContinuationOwned *bool
	if !interruptedAuthorization {
		if err := s.repairRunningSession(ctx, sess); err != nil {
			return nil, err
		}
	} else {
		// interruptRestoredAuthorizationLocked already durably saved sess
		// StateRunning, correct ONLY because this function is about to hand it
		// to a real Engine.Run below. Every return between here and that
		// handoff leaves the same durable StateRunning with no owning run —
		// the exact stranded-snapshot shape repairRunningSession exists for.
		owned := false
		interruptedContinuationOwned = &owned
		defer func() {
			if !*interruptedContinuationOwned {
				_ = s.repairRunningSession(context.WithoutCancel(ctx), sess)
			}
		}()
	}
	if interruptedAuthorization {
		// A restored broker authorization has already been repaired to an
		// interrupted terminal result. An ordinary prompt must not turn that
		// repair into a brokerless continuation: only the authorization control
		// owns the paired result/resolution lifecycle.
		return nil, fmt.Errorf("%w: restored MCP authorization requires its control", ErrFailedPrecondition)
	}
	if err := s.attachLiveInstructions(sess, true); err != nil {
		return nil, err
	}
	// The early open above took the request's token; this open runs after the
	// repair saves.
	engine, env, governanceRoot, err := s.lateEngineAndEnvironmentFor(ctx, sess)
	if err != nil {
		return nil, err
	}
	if err := s.awaitContextWindow(ctx, id); err != nil {
		return nil, err
	}
	// Mint this run's identity and stamp it on the aggregate BEFORE launching, so
	// the id is on the snapshot the moment the run can park awaiting an approval —
	// which is what lets a cross-process resume continue THE SAME run rather than
	// mint a second one. Every prompt-entry path funnels through here
	// (StartRun, scheduler fires, steer promotion, plan-approved proceed runs), so
	// this is the one mint site for a new run. The run's owner is recorded with
	// it. A retry or a resume mints nothing: it continues the stored run and owner.
	runID := newRunID()
	runOwner := newRunOwner(ctx, sess, purpose)
	// Acquire first: an entry re-entered after ErrExecutorReplacing lists once.
	env, err = s.acquireExecution(ctx, st, sess, runID, env)
	if err != nil {
		return nil, err
	}
	// A scheduled run lists its gateway tools as this run, before the model's
	// first turn, and runs on the engine rebuilt over them.
	if rebuilt, err := s.prepareScheduledRunCatalogue(ctx, sess, runID, runOwner); err != nil {
		return nil, err
	} else if rebuilt != nil {
		engine = rebuilt
	}
	sess.BeginRunFor(runID, runOwner)
	if !leaseHeld() {
		return nil, fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	ctx = s.rootedRunContext(ctx, sess, governanceRoot)
	run, err := s.promoteRunAdmission(id, st, stopAdmission, func() *agent.Run {
		return engine.Run(ctx, sess, env, agent.RunRequest{Text: text, Parts: parts, RunID: runID, CanPresentAuthorization: canPresentAuthorization})
	})
	if err != nil {
		return nil, err
	}
	// engine.Run is now actively driving sess in its own goroutine and owns its
	// persistence from here — the deferred repair above must stand down.
	if interruptedContinuationOwned != nil {
		*interruptedContinuationOwned = true
	}
	promoted = true
	s.startExecutionRenewal(id, st, run)
	return run, nil
}

func (s *Service) repairRunningSession(ctx context.Context, sess *session.Session) error {
	if sess.State != session.StateRunning {
		return nil
	}
	if err := sess.Abandon(); err != nil {
		return fmt.Errorf("server: abandon stale running session: %w", err)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return fmt.Errorf("server: persist abandoned session: %w", err)
	}
	return nil
}

// RunAskAcknowledgement is the bounded correlation returned by ResolveRunAsk.
type RunAskAcknowledgement struct {
	RunID string
	AskID string
}

// RunControlAcknowledgement is the bounded correlation returned by CancelRun.
type RunControlAcknowledgement struct {
	RunID string
}

// RunSteerAcknowledgement is the bounded correlation returned by strict steer
// and retraction controls.
type RunSteerAcknowledgement struct {
	Outcome   agent.SteerOutcome
	RunID     string
	MessageID string
}

// ResolveRunAsk resolves exactly one ordinary ask on one exact run. A restored
// awaiting run is accepted under the caller context, then driven and relayed by
// the Service lifecycle independently of the unary request.
func (s *Service) ResolveRunAsk(ctx context.Context, id session.SessionID, expectedRunID, askID string, verdict session.ApprovalVerdict) (RunAskAcknowledgement, error) {
	if expectedRunID == "" || askID == "" {
		return RunAskAcknowledgement{}, fmt.Errorf("%w: expected_run_id and ask_id are required", ErrInvalidArgument)
	}
	if !validRunAskVerdict(verdict) {
		return RunAskAcknowledgement{}, fmt.Errorf("%w: verdict is invalid", ErrInvalidArgument)
	}
	if ctx.Err() != nil {
		return RunAskAcknowledgement{}, ctx.Err()
	}
	if _, err := s.GetSession(ctx, id); err != nil {
		return RunAskAcknowledgement{}, err
	}
	generation := s.captureRunEntryGeneration(id)
	if s.draining.Load() {
		return RunAskAcknowledgement{}, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}

	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st != nil && st.run != nil {
		return s.resolveLiveRunAsk(ctx, id, st, expectedRunID, askID, verdict, generation)
	}
	return s.resolvePersistedRunAsk(ctx, id, expectedRunID, agent.ApprovalResolution{AskID: askID, Verdict: verdict}, false, generation)
}

// ResolveScopedRunAsk resolves one guardrail-scoped ask on one exact run while
// preserving the purpose acknowledgement displayed to the operator.
func (s *Service) ResolveScopedRunAsk(ctx context.Context, id session.SessionID, expectedRunID string, resolution agent.ApprovalResolution) (RunAskAcknowledgement, error) {
	if expectedRunID == "" || resolution.AskID == "" {
		return RunAskAcknowledgement{}, fmt.Errorf("%w: expected_run_id and ask_id are required", ErrInvalidArgument)
	}
	if !validRunAskVerdict(resolution.Verdict) {
		return RunAskAcknowledgement{}, fmt.Errorf("%w: verdict is invalid", ErrInvalidArgument)
	}
	if ctx.Err() != nil {
		return RunAskAcknowledgement{}, ctx.Err()
	}
	if _, err := s.GetSession(ctx, id); err != nil {
		return RunAskAcknowledgement{}, err
	}
	generation := s.captureRunEntryGeneration(id)
	if s.draining.Load() {
		return RunAskAcknowledgement{}, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}

	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st != nil && st.run != nil {
		return s.resolveLiveScopedRunAsk(ctx, id, st, expectedRunID, resolution, generation)
	}
	return s.resolvePersistedRunAsk(ctx, id, expectedRunID, resolution, true, generation)
}
func (s *Service) resolveLiveRunAsk(ctx context.Context, id session.SessionID, st *runState, expectedRunID, askID string, verdict session.ApprovalVerdict, generation runEntryGeneration) (RunAskAcknowledgement, error) {
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return RunAskAcknowledgement{}, ctx.Err()
	}
	run, err := s.liveRunForControlLocked(id, st, expectedRunID, generation)
	if err != nil {
		return RunAskAcknowledgement{}, err
	}
	switch run.ResolveOrdinaryAsk(askID, verdict) {
	case agent.AskResolutionResolved:
		st.resolvedAskID = askID
		st.recordExactApprovalContext(ctx, askID)
		return RunAskAcknowledgement{RunID: run.RunID(), AskID: askID}, nil
	case agent.AskResolutionPlanOriginated:
		return RunAskAcknowledgement{}, ErrPlanResolutionRequired
	default:
		return RunAskAcknowledgement{}, ErrAskNotPending
	}
}

func (s *Service) resolveLiveScopedRunAsk(ctx context.Context, id session.SessionID, st *runState, expectedRunID string, resolution agent.ApprovalResolution, generation runEntryGeneration) (RunAskAcknowledgement, error) {
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return RunAskAcknowledgement{}, ctx.Err()
	}
	run, err := s.liveRunForControlLocked(id, st, expectedRunID, generation)
	if err != nil {
		return RunAskAcknowledgement{}, err
	}
	if st.acceptedApproval != nil && st.acceptedApproval.AskID == resolution.AskID {
		if *st.acceptedApproval == resolution {
			return RunAskAcknowledgement{RunID: run.RunID(), AskID: resolution.AskID}, nil
		}
		return RunAskAcknowledgement{}, fmt.Errorf("%w: ask was already resolved", agent.ErrApprovalNotPending)
	}
	if err := run.ResolveApproval(resolution); err != nil {
		return RunAskAcknowledgement{}, err
	}
	st.resolvedAskID = resolution.AskID
	st.recordExactApprovalContext(ctx, resolution.AskID)
	return RunAskAcknowledgement{RunID: run.RunID(), AskID: resolution.AskID}, nil
}

func validRunAskVerdict(verdict session.ApprovalVerdict) bool {
	switch verdict {
	case session.VerdictDeny, session.VerdictAllowOnce, session.VerdictAllowAlways:
		return true
	default:
		return false
	}
}

// validatePersistedRunAsk validates the complete restart-resume authority of an
// exact ask. It is deliberately shared by the pre-lease and post-lease snapshots:
// the first rejects cheap mismatches, while the second is the authoritative
// decision after distributed ownership has been acquired.
func (s *Service) validatePersistedRunAsk(sess *session.Session, expectedRunID string, resolution agent.ApprovalResolution, scoped bool) error {
	if err := checkExpectedRun(expectedRunID, sess.RunID()); err != nil {
		return err
	}
	if sess.State != session.StateAwaiting {
		return checkExpectedRun(expectedRunID, "")
	}
	pending, ok := sess.PendingAsk()
	if !ok || pending.AskID != resolution.AskID {
		if scoped {
			return fmt.Errorf("%w: ask is unknown, stale, or already resolved", agent.ErrApprovalNotPending)
		}
		return ErrAskNotPending
	}
	if scoped {
		if err := agent.ValidateApprovalResolution(pending, resolution); err != nil {
			return err
		}
	} else {
		if !pending.Origin.Ordinary() {
			return ErrPlanResolutionRequired
		}
		if err := agent.ValidateApprovalResolution(pending, resolution); err != nil {
			return err
		}
	}
	return s.validatePersistedWorkspace(sess)
}

func (s *Service) resolvePersistedRunAsk(
	ctx context.Context,
	id session.SessionID,
	expectedRunID string,
	resolution agent.ApprovalResolution,
	scoped bool,
	generation runEntryGeneration,
) (RunAskAcknowledgement, error) {
	return reenterAfterExecutorReplacement(ctx, s, id, func() (RunAskAcknowledgement, error) {
		return s.resolvePersistedRunAskOnce(ctx, id, expectedRunID, resolution, scoped, generation)
	})
}

//nolint:gocyclo // restart resolution keeps validation, admission, context transfer, and exact-once relay together.
func (s *Service) resolvePersistedRunAskOnce(
	ctx context.Context,
	id session.SessionID,
	expectedRunID string,
	resolution agent.ApprovalResolution,
	scoped bool,
	generation runEntryGeneration,
) (RunAskAcknowledgement, error) {
	resumeUnlock := s.resumeMu.lock(id)
	defer resumeUnlock()
	entryUnlock := s.runEntryMu.lock(id)
	defer entryUnlock()
	if ctx.Err() != nil {
		return RunAskAcknowledgement{}, ctx.Err()
	}
	if s.validateRunEntryGeneration(id, generation) != nil {
		return RunAskAcknowledgement{}, checkExpectedRun(expectedRunID, "")
	}

	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st != nil && st.run != nil {
		if scoped {
			return s.resolveLiveScopedRunAsk(ctx, id, st, expectedRunID, resolution, generation)
		}
		return s.resolveLiveRunAsk(ctx, id, st, expectedRunID, resolution.AskID, resolution.Verdict, generation)
	}

	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return RunAskAcknowledgement{}, err
	}
	if err := s.validatePersistedRunAsk(sess, expectedRunID, resolution, scoped); err != nil {
		return RunAskAcknowledgement{}, err
	}

	st, admissionCtx, err := s.beginRunAdmission(ctx, id, sess, true)
	if err != nil {
		return RunAskAcknowledgement{}, err
	}
	promoted := false
	defer s.cleanupRunAdmission(id, st, &promoted)
	if err := s.acquireLease(admissionCtx, id); err != nil {
		return RunAskAcknowledgement{}, err
	}
	requestLeaseCtx, stopRequestLease, leaseHeld := s.mutationLeaseContext(admissionCtx, id)
	defer func() {
		if !promoted {
			stopRequestLease()
		}
	}()
	// The snapshot read before Acquire was only a preflight. Another owner may
	// have advanced the session while this request waited for the distributed
	// lease, so reload and repeat the full exact-run/ask/origin/placement proof
	// before constructing an engine or applying an allow-once verdict.
	sess, err = s.GetSession(requestLeaseCtx, id)
	if err != nil {
		return RunAskAcknowledgement{}, err
	}
	if err := s.validatePersistedRunAsk(sess, expectedRunID, resolution, scoped); err != nil {
		return RunAskAcknowledgement{}, err
	}
	if err := s.admitStoredMode(sess); err != nil {
		return RunAskAcknowledgement{}, err
	}
	st.persistMu.Lock()
	s.mu.Lock()
	if s.runs[id] != st || st.cancelling || st.cancelSignaled {
		s.mu.Unlock()
		st.persistMu.Unlock()
		return RunAskAcknowledgement{}, checkExpectedRun(expectedRunID, "")
	}
	st.sess = sess
	s.mu.Unlock()
	st.persistMu.Unlock()
	engine, env, governanceRoot, err := s.engineAndEnvironmentFor(requestLeaseCtx, sess)
	if err != nil {
		return RunAskAcknowledgement{}, err
	}
	if err := s.awaitContextWindow(requestLeaseCtx, id); err != nil {
		return RunAskAcknowledgement{}, err
	}
	if ctx.Err() != nil {
		return RunAskAcknowledgement{}, ctx.Err()
	}
	if !leaseHeld() {
		return RunAskAcknowledgement{}, fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	env, err = s.acquireExecution(requestLeaseCtx, st, sess, sess.RunID(), env)
	if err != nil {
		return RunAskAcknowledgement{}, err
	}

	ownedCtx, stopOwned := s.detachedControlContext(ctx)
	ownedLeaseCtx, stopOwnedLease, _ := s.mutationLeaseContext(ownedCtx, id)
	stopRun := func() {
		stopOwnedLease()
		stopOwned()
		stopRequestLease()
	}
	if !s.reserveDetachedControlRelay() {
		stopOwnedLease()
		stopOwned()
		return RunAskAcknowledgement{}, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	relayReserved := true
	defer func() {
		if relayReserved {
			s.detachedControlWG.Done()
		}
	}()
	if scoped {
		st.persistMu.Lock()
		accepted := resolution
		st.acceptedApproval = &accepted
		st.persistMu.Unlock()
	}
	run, err := s.promoteDetachedRunAdmission(ctx, id, st, stopRun, func() *agent.Run {
		return engine.ResumeApproval(s.rootedRunContext(ownedLeaseCtx, sess, governanceRoot), sess, env, resolution.AskID, resolution.Verdict)
	})
	if err != nil {
		if scoped {
			st.persistMu.Lock()
			st.acceptedApproval = nil
			st.persistMu.Unlock()
		}
		stopOwnedLease()
		stopOwned()
		return RunAskAcknowledgement{}, err
	}
	promoted = true
	s.startExecutionRenewal(id, st, run)
	go func() {
		defer s.detachedControlWG.Done()
		s.relayDetachedControlRun(ownedLeaseCtx, id, run)
	}()
	relayReserved = false
	return RunAskAcknowledgement{RunID: expectedRunID, AskID: resolution.AskID}, nil
}

func (s *Service) reserveDetachedControlRelay() bool {
	s.detachedControlMu.Lock()
	defer s.detachedControlMu.Unlock()
	if s.detachedControlClosed {
		return false
	}
	s.detachedControlWG.Add(1)
	return true
}

func (s *Service) closeDetachedControlAdmission() {
	s.detachedControlMu.Lock()
	s.detachedControlClosed = true
	s.detachedControlMu.Unlock()
}

func (s *Service) waitDetachedControlRelays() {
	s.waitBounded(func() {
		s.detachedControlWG.Wait()
	}, "timed out waiting for detached control relays; abandoning")
}

func (s *Service) waitBounded(wait func(), timeoutWarning string) {
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(engineCloseTimeout):
		s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, timeoutWarning,
			"timeout", engineCloseTimeout.String())
	}
}

func (s *Service) detachedControlContext(request context.Context) (context.Context, context.CancelFunc) {
	// Detached work is server-owned, not the user's request, so it has no
	// access token to open a broker session with.
	ctx, cancel := context.WithCancel(detachFromRequest(context.WithoutCancel(request)))
	shutdown := s.shutdownCtx
	if shutdown == nil {
		shutdown = context.Background()
	}
	stopShutdown := context.AfterFunc(shutdown, cancel)
	return ctx, func() {
		stopShutdown()
		cancel()
	}
}

func (s *Service) promoteDetachedRunAdmission(request context.Context, id session.SessionID, st *runState, stop context.CancelFunc, launch func() *agent.Run) (*agent.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.Err() != nil {
		return nil, request.Err()
	}
	if s.runs[id] != st || st.cancelling || s.draining.Load() {
		return nil, checkExpectedRun(st.sess.RunID(), "")
	}
	if err := s.validateHeldLeaseLocked(id); err != nil {
		return nil, err
	}
	// The launch fence also covers the admitted mode: the aggregate about to
	// execute is st.sess, whatever reload last replaced it.
	if err := s.admitStoredMode(st.sess); err != nil {
		return nil, err
	}
	run := launch()
	st.run = run
	st.runContextStop = stop
	st.admissionCancel = nil
	return run, nil
}

func (s *Service) relayDetachedControlRun(ctx context.Context, id session.SessionID, run *agent.Run) {
	// The owned context cancels the engine on lease loss or Service shutdown.
	// Persistence must still drain the resulting terminal tail, so retain its
	// values while detaching cancellation exactly as the HTTP/gRPC relays do.
	relayCtx := context.WithoutCancel(ctx)
	recorder := NewRunEventRecorder(relayCtx, s, id)
	for ev := range run.Events() {
		s.relayEvent(ctx, id, ev, true, recorder)
	}
	// Flush the buffered tail before the run settles: settling can release the
	// session lease (Config.LeaseReleaseWhenIdle), after which an append is refused.
	recorder.Close()
	s.finishRelayRun(relayCtx, id, run)
}

func (s *Service) validateHeldLeaseLocked(id session.SessionID) error {
	if s.cfg.SessionLease == nil || s.leaseDisabled {
		return nil
	}
	h := s.heldLeases[id]
	if h == nil || !h.valid || h.ctx.Err() != nil {
		return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	return nil
}

// liveRunForControlLocked applies the one exact-live transition gate shared by
// every prompt-free run control. The caller holds st.persistMu and s.mu; keeping
// the generation, registry, lifecycle, exact-run, and live-lease checks here
// preserves one error precedence before each endpoint performs its own action.
func (s *Service) liveRunForControlLocked(id session.SessionID, st *runState, expectedRunID string, generation runEntryGeneration) (*agent.Run, error) {
	if s.validateRunEntryGenerationLocked(id, generation) != nil || s.runs[id] != st || st.run == nil || st.cancelling || st.cancelSignaled || st.run.Outcome() != agent.RunOutcomeUnknown {
		return nil, checkExpectedRun(expectedRunID, "")
	}
	if err := checkExpectedRun(expectedRunID, st.run.RunID()); err != nil {
		return nil, err
	}
	if err := s.validateHeldLeaseLocked(id); err != nil {
		return nil, err
	}
	return st.run, nil
}

// CancelRun cancels only the exact addressed live run.
func (s *Service) CancelRun(ctx context.Context, id session.SessionID, expectedRunID string) (RunControlAcknowledgement, error) {
	if expectedRunID == "" {
		return RunControlAcknowledgement{}, fmt.Errorf("%w: expected_run_id is required", ErrInvalidArgument)
	}
	generation := s.captureRunEntryGeneration(id)
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return RunControlAcknowledgement{}, err
	}
	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st == nil || st.run == nil {
		if err := checkExpectedRun(expectedRunID, sess.RunID()); err != nil {
			return RunControlAcknowledgement{}, err
		}
		if sess.State == session.StateAwaiting {
			return RunControlAcknowledgement{}, ErrNoActiveRun
		}
		return RunControlAcknowledgement{}, checkExpectedRun(expectedRunID, "")
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return RunControlAcknowledgement{}, ctx.Err()
	}
	run, err := s.liveRunForControlLocked(id, st, expectedRunID, generation)
	if err != nil {
		return RunControlAcknowledgement{}, err
	}
	st.cancelSignaled = true
	run.Cancel()
	return RunControlAcknowledgement{RunID: expectedRunID}, nil
}

// SteerRun enqueues only on the exact addressed live run and never promotes.
func (s *Service) SteerRun(ctx context.Context, id session.SessionID, expectedRunID, text string, parts []session.Content, messageID string) (RunSteerAcknowledgement, error) {
	if expectedRunID == "" || text == "" && len(parts) == 0 {
		return RunSteerAcknowledgement{}, fmt.Errorf("%w: expected_run_id and steer content are required", ErrInvalidArgument)
	}
	if err := validateSteerMessageID(messageID); err != nil {
		return RunSteerAcknowledgement{}, err
	}
	if _, err := s.GetSession(ctx, id); err != nil {
		return RunSteerAcknowledgement{}, err
	}
	generation := s.captureRunEntryGeneration(id)
	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st == nil {
		return RunSteerAcknowledgement{}, checkExpectedRun(expectedRunID, "")
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return RunSteerAcknowledgement{}, ctx.Err()
	}
	run, err := s.liveRunForControlLocked(id, st, expectedRunID, generation)
	if err != nil {
		return RunSteerAcknowledgement{}, err
	}
	outcome, err := run.EnqueueSteerWithMessageID(text, parts, messageID)
	if err != nil {
		return RunSteerAcknowledgement{}, fmt.Errorf("server: steer enqueue: %w", err)
	}
	if outcome == agent.SteerTooLate {
		return RunSteerAcknowledgement{}, checkExpectedRun(expectedRunID, "")
	}
	return RunSteerAcknowledgement{Outcome: outcome, RunID: expectedRunID, MessageID: messageID}, nil
}

// CancelRunSteer retracts only from the exact addressed live run.
func (s *Service) CancelRunSteer(ctx context.Context, id session.SessionID, expectedRunID, messageID string) (RunSteerAcknowledgement, error) {
	if expectedRunID == "" {
		return RunSteerAcknowledgement{}, fmt.Errorf("%w: expected_run_id is required", ErrInvalidArgument)
	}
	if err := validateSteerMessageID(messageID); err != nil {
		return RunSteerAcknowledgement{}, err
	}
	if _, err := s.GetSession(ctx, id); err != nil {
		return RunSteerAcknowledgement{}, err
	}
	return s.cancelRunSteer(ctx, id, expectedRunID, messageID, s.captureRunEntryGeneration(id))
}

func (s *Service) cancelRunSteer(ctx context.Context, id session.SessionID, expectedRunID, messageID string, generation runEntryGeneration) (RunSteerAcknowledgement, error) {
	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st == nil {
		return RunSteerAcknowledgement{}, checkExpectedRun(expectedRunID, "")
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return RunSteerAcknowledgement{}, ctx.Err()
	}
	run, err := s.liveRunForControlLocked(id, st, expectedRunID, generation)
	if err != nil {
		return RunSteerAcknowledgement{}, err
	}
	outcome, err := run.CancelSteer()
	if err != nil {
		return RunSteerAcknowledgement{}, fmt.Errorf("server: steer cancel: %w", err)
	}
	return RunSteerAcknowledgement{Outcome: outcome, RunID: expectedRunID, MessageID: messageID}, nil
}

// Steer routes an operator steer (mid-run injected input, issue #512) for a
// session to the right home. It is the Service-level routing decision the
// wire-facing steer handler drives: the steer NEVER drops silently.
//
//   - LIVE run: if a run is registered AND its steer inbox still accepts it,
//     the text enqueues to that run's steer inbox (the run drains it at the next
//     turn boundary) and the function reports the engine's authoritative outcome
//     (accepted / appended) with promoted=false.
//   - LOST TERMINAL RACE: no live run, or the live run's inbox already closed
//     (the engine reported too_late — the run went terminal behind the caller's
//     "still running" belief): the steer is PROMOTED into a fresh follow-up run
//     through the EXISTING hardened run-entry funnel — StartRunContent
//     (loadAndReopen + the lease + recover-if-completed / interrupt-if-cancelled
//     / recover-if-failed / abandon-if-crash-orphaned-running) — exactly like a
//     normal follow-up prompt, and reported as (agent.SteerTooLate, true).
//
// The returned promotedRun (non-nil only when promoted) is the registered
// follow-up run the caller must drain + FinishRun, exactly as StartRunContent's
// caller does. An unknown session id yields ErrNotFound (via the funnel); a
// terminal-state repair failure surfaces as the funnel's error.
//
// messageID is the client-minted correlation id of the Steer frame ("" when the
// caller supplied none). The engine parks it atomically with the pending content
// so the EvSteer drain echo carries the exact bundle watermark. The ACK-side echo
// is the caller's own frame field.
func (s *Service) Steer(ctx context.Context, id session.SessionID, text string, parts []session.Content, messageID, expectedRunID string) (agent.SteerOutcome, bool, *agent.Run, error) {
	generation := s.captureRunEntryGeneration(id)
	// Authorize before touching the in-memory registry or the run-entry funnel:
	// a steer injects caller input into a run / drives a follow-up, so a foreign
	// request must be absence-equivalent (ErrNotFound), mirroring Cancel/Approve.
	if _, err := s.GetSession(ctx, id); err != nil {
		return agent.SteerTooLate, false, nil, err
	}
	if err := validateSteerMessageID(messageID); err != nil {
		return agent.SteerTooLate, false, nil, err
	}
	// Live-run fast path: validate the exact lease hold and enqueue while holding
	// the service lock, ordering admission atomically against lease invalidation.
	s.mu.Lock()
	if err := s.validateRunEntryGenerationLocked(id, generation); err != nil {
		s.mu.Unlock()
		return agent.SteerTooLate, false, nil, err
	}
	st := s.runs[id]
	if st != nil && st.run != nil {
		if st.cancelling {
			s.mu.Unlock()
			return agent.SteerTooLate, false, nil, ErrNoActiveRun
		}
		if s.cfg.SessionLease != nil && !s.leaseDisabled {
			h := s.heldLeases[id]
			if h == nil || !h.valid || h.ctx.Err() != nil {
				s.mu.Unlock()
				return agent.SteerTooLate, false, nil, fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
			}
		}
		run := st.run
		if err := checkExpectedRun(expectedRunID, run.RunID()); err != nil {
			s.mu.Unlock()
			return agent.SteerTooLate, false, nil, err
		}
		outcome, err := run.EnqueueSteerWithMessageID(text, parts, messageID)
		s.mu.Unlock()
		if err == nil && outcome != agent.SteerTooLate {
			return outcome, false, nil, nil
		}
		if err != nil {
			return outcome, false, nil, fmt.Errorf("server: steer enqueue: %w", err)
		}
	} else {
		s.mu.Unlock()
	}
	// Terminal race → promote through the run-entry funnel. An unknown id or an
	// unrepaired-terminal-state error surfaces here rather than ever dropping.
	//
	// Drain-grace: the too_late steer usually arrives in
	// the TERMINATE WINDOW — the original run went terminal (its inbox closed)
	// but its relay is still draining, so the run is still REGISTERED and a bare
	// StartRunContent would hit the funnel's IsLive / StateRunning guards and
	// drop the steer with a bare too_late ack. The promote path is the ONE place
	// that must wait out that drain: only a terminal-but-still-registered run
	// can deregister within steerPromoteGrace (a genuinely in-flight run's relay
	// drains continuously, so the lapse correctly refuses it), and ONLY the
	// promoted steer pays the wait — the shared funnel stays byte-identical, so
	// a concurrent legitimate prompt on the same live session is never wrongly
	// delayed.
	// STRICT STEER: a caller that named a specific run did NOT ask to
	// start a different one. Promotion is the right default for an unqualified
	// steer — the operator meant "say this to the agent", and a fresh follow-up
	// run says it — but it is the wrong answer for "say this to run X", where X
	// has already ended. Refusing is the honest outcome, and it is what lets an
	// SDK offer a steer that never surprises a caller with an extra run.
	//
	// The guard is here rather than at the top because the live path above may
	// still succeed: expected_run_id only forbids PROMOTION, it does not forbid
	// steering the run it names.
	if expectedRunID != "" {
		return agent.SteerTooLate, false, nil, checkExpectedRun(expectedRunID, "")
	}
	s.notifySteerPromotionStarted()
	promotedRun, err := s.promotedSteerRun(ctx, id, text, parts, generation)
	if err != nil {
		return agent.SteerTooLate, false, nil, err
	}
	return agent.SteerTooLate, true, promotedRun, nil
}

// promotedSteerRun is Service.Steer's promote path: try the funnel
// once, and only on a liveness conflict await the original run's deregister
// (bounded by steerPromoteGrace) then retry — so the just-terminal,
// still-draining run clears and the follow-up drives through the hardened
// funnel instead of dropping the steer. Holding the wait HERE — never inside
// the shared StartRunContent — keeps the concurrent-live-prompt contract
// byte-identical: only the promoted steer waits out a drain, so a prompt on a
// genuinely-live session is not slowed by the grace. An unknown session id
// surfaces ErrNotFound from the first funnel call.
func (s *Service) promotedSteerRun(ctx context.Context, id session.SessionID, text string, parts []session.Content, generation runEntryGeneration) (*agent.Run, error) {
	run, err := s.startRunContent(ctx, id, text, parts, runPurposeChat, generation, false, false)
	if err == nil {
		s.notifySteerPromotionRegistered()
		return run, nil // no live run blocked the entry — promoted immediately
	}
	if !errors.Is(err, ErrFailedPrecondition) {
		return nil, err // not a liveness conflict — surface it (e.g. ErrNotFound)
	}
	// Liveness conflict: the original run is still registered. If it is the
	// terminal-but-draining run the grace exists for, it clears within
	// steerPromoteGrace; a run still registered at the lapse is genuinely
	// in-flight (its relay drains continuously), so the lapse refuses the
	// promotion. Only a terminal-but-still-registered run can possibly
	// deregister inside the grace, so the wait is near-zero after the relay
	// finished and correctly bounds the refusal.
	if !s.awaitRunDeregister(ctx, id, steerPromoteGrace) {
		return nil, err // the run is genuinely in-flight — refuse the promotion
	}
	// Registry cleared: the original relay finished and the run's final terminal
	// state is durable. Drive the follow-up through the hardened funnel, which
	// now sees the terminal state and reopens it.
	run, err = s.startRunContent(ctx, id, text, parts, runPurposeChat, generation, false, false)
	if err == nil {
		s.notifySteerPromotionRegistered()
	}
	return run, err
}

func (s *Service) notifySteerPromotionStarted() {
	s.mu.Lock()
	notify := s.steerPromotionStarted
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (s *Service) notifySteerPromotionRegistered() {
	s.mu.Lock()
	notify := s.steerPromotionRegistered
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// CancelSteer retracts the session's live run's PENDING (un-drained) steer,
// reporting the engine's authoritative outcome (retracted / none_pending). It is
// the Service-level owner of the steer_cancel route —
// the wire handler drives THIS (mirror of how Cancel routes through the
// Service), so the live-run lookup stays single-owner and the deferred HTTP/SSE
// steer endpoint reuses the same Service decision rather than re-deriving it. A
// steer that already drained at a turn boundary is ordinary recorded history and
// cannot be retracted (the engine reports none_pending then: the drain won). A
// session with no live run reports none_pending (there is no inbox to retract
// from — the steer that would be pending is already lost with its run; the
// inbox is a best-effort in-memory contract). expectedRunID has the same
// optional strictness
// as the other run controls: when set, no absent or replacement run may be
// touched. The wire's steer_cancel message_id never crosses the Service (the
// ack-side echo is the caller's own frame field), so the signature stays
// correlation-id-free.
func (s *Service) CancelSteer(ctx context.Context, id session.SessionID, expectedRunID string) (agent.SteerOutcome, error) {
	// Authorize before the registry read, mirroring Cancel: a foreign request is
	// absence-equivalent (ErrNotFound), never a peek at another caller's inbox.
	if _, err := s.GetSession(ctx, id); err != nil {
		return agent.SteerNonePending, err
	}
	s.mu.Lock()
	st := s.runs[id]
	if st == nil || st.run == nil {
		s.mu.Unlock()
		if expectedRunID != "" {
			return agent.SteerNonePending, checkExpectedRun(expectedRunID, "")
		}
		return agent.SteerNonePending, nil
	}
	run := st.run
	if err := checkExpectedRun(expectedRunID, run.RunID()); err != nil {
		s.mu.Unlock()
		return agent.SteerNonePending, err
	}
	outcome, err := run.CancelSteer()
	s.mu.Unlock()
	if err != nil {
		return outcome, fmt.Errorf("server: steer cancel: %w", err)
	}
	return outcome, nil
}

// maxSteerMessageIDRunes bounds a client-minted message id before it enters the
// engine bundle and every downstream log, event, or diagnostic echo.
const maxSteerMessageIDRunes = 64

func validateSteerMessageID(messageID string) error {
	if utf8.RuneCountInString(messageID) > maxSteerMessageIDRunes {
		return fmt.Errorf("%w: message_id exceeds %d characters", ErrInvalidArgument, maxSteerMessageIDRunes)
	}
	return nil
}

// isDelegationChildSessionID reports whether id carries one of the delegation
// families' child-session id prefixes: agent.SubagentSessionPrefix,
// agent.ParallelSessionPrefix, agent.TeamSessionPrefix — the engine's exported
// id-minting convention (engine/agent/childregistry.go), the same source
// internal/app/childgc.go's childSessionPrefixes and
// internal/app/scheduler_delivery_run.go's isNonDeliverableOrigin both consume
// (this package cannot import internal/app without a cycle, so the check is
// duplicated against the SAME upstream constants rather than a shared helper).
// It deliberately does NOT match the `sched--` schedule-fire prefix: fire
// sessions ARE legitimately started via StartRunContent (scheduler_fire.go).
func isDelegationChildSessionID(id session.SessionID) bool {
	s := string(id)
	return strings.HasPrefix(s, agent.SubagentSessionPrefix) ||
		strings.HasPrefix(s, agent.ParallelSessionPrefix) ||
		strings.HasPrefix(s, agent.TeamSessionPrefix)
}

func hasLegacyNonChatPrefix(id session.SessionID) bool {
	return isDelegationChildSessionID(id) || strings.HasPrefix(string(id), scheduleFireSessionPrefix)
}

func admitRunPurpose(sess *session.Session, purpose runPurpose) error {
	if sess == nil {
		return fmt.Errorf("%w: session metadata is unavailable", ErrInvalidArgument)
	}
	if err := session.ValidateSessionMetadata(sess.Kind, sess.Relationship); err != nil {
		return fmt.Errorf("%w: invalid session metadata: %v", ErrInvalidArgument, err)
	}
	kind := sess.Kind
	if kind == "" {
		kind = session.SessionKindUnknown
	}
	switch purpose {
	case runPurposeChat:
		if (kind == session.SessionKindMain || kind == session.SessionKindDebug) && !hasLegacyNonChatPrefix(sess.ID) {
			return nil
		}
	case runPurposeScheduler:
		if kind == session.SessionKindScheduled ||
			(kind == session.SessionKindUnknown && strings.HasPrefix(string(sess.ID), scheduleFireSessionPrefix)) {
			return nil
		}
	}
	return fmt.Errorf("%w: session %q is not eligible for this run purpose", ErrInvalidArgument, sess.ID)
}

// engineAndEnvironmentFor resolves the engine + environment a loaded session should run
// on, rehydrating a per-session engine when the session needs one but its in-memory
// registration did not survive a restart. It is the SINGLE resolution point shared
// by the prompt run-entry (StartRunContent) and the awaiting-approval re-entry
// (resumeFromAwaiting) so the two paths cannot drift — both rebuild the SAME engine
// for a rehydrated model-routed or no-FS session. Every path exactly reattaches
// the persisted EnvironmentRef; neither path follows the current default.
//
// Resolution order: exact placement reattachment validates the durable binding first.
// An authorized per-session environment overlay (for example ACP buffers) may then be
// used only when its identity and namespace match that binding. A per-session engine
// (client MCP, provider/model routing, no-fs, or non-default placement root) is
// preferred; otherwise the shared engine is used.
//
// MODE→MODEL RE-RESOLUTION widens the rebuild trigger between
// turns, never mid-stream (this runs at the run-entry funnel, after loadAndReopen
// drove the session idle; SetMode is rejected mid-turn, so the model is fixed per
// turn). Two cases beyond restart-rehydration:
//   - CASE 1 — a per-session engine is registered but its builtForMode no longer
//     matches the session's current Mode (the session switched plan↔execute since the
//     engine was built): REBUILD it through the shared factory path so the new turn
//     runs on the re-resolved model.
//   - CASE 2 — no per-session engine, a DEFAULT-FS session (no restart-rehydration
//     trigger), but ModeNeedsEngine reports this mode resolves a different model (a
//     plan slot is active): PROMOTE the default-FS session to a per-session factory
//     engine. ModeNeedsEngine is nil (no plan slot) ⇒ this never fires and the session
//     keeps the shared engine.
func (s *Service) engineAndEnvironmentFor(ctx context.Context, sess *session.Session) (*agent.Engine, tool.Environment, string, error) { //nolint:gocyclo // the per-session engine/environment resolution is inherently branched
	id := sess.ID
	attribution := s.resolvedModelFor(sess)
	sess.SetUsageAttribution(attribution.ProviderID, attribution.ModelID)
	engine := s.cfg.Engine
	s.mu.Lock()
	se, hasEngine := s.sessionEngines[id]
	if hasEngine {
		se.lastUsed = s.cfg.Now()
	}
	envOverride, hasEnvOverride := s.sessionEnvironments[id]
	s.mu.Unlock()
	if !sess.EnvironmentRef.Valid() {
		return nil, tool.Environment{}, "", ErrInvalidPlacementSelection
	}
	// Every run path passes here, so the agent never runs without its broker
	// session: this reopens it after a restart and retries an open that failed
	// at create.
	if err := s.openIdentityBrokerSession(ctx, sess); err != nil {
		return nil, tool.Environment{}, "", err
	}
	verified, err := s.sessionPlacement(ctx, sess)
	if err != nil {
		return nil, tool.Environment{}, "", err
	}
	if recorded := s.enforcedCapabilities(sess); recorded != nil &&
		checkAdmittedCapabilities(recorded, verified.AdmittedCapabilities) != nil {
		return nil, tool.Environment{}, "", ErrPlacementChanged
	}
	if verified.Environment, err = s.withSessionReadLedger(id, verified.Environment); err != nil {
		return nil, tool.Environment{}, "", err
	}
	verifiedPlacement := &verified
	governanceRoot, err := PlacementGovernanceRoot(verified)
	if err != nil {
		return nil, tool.Environment{}, "", err
	}
	if hasEnvOverride {
		if err := s.validateEnvironmentOverride(sess, envOverride, verifiedPlacement.Environment); err != nil {
			return nil, tool.Environment{}, "", err
		}
	}
	desiredRuntimeRevision := s.cfg.SharedEngineRevision
	if s.cfg.OperationRevision != nil {
		if revision, pinned := s.cfg.OperationRevision(ctx); pinned || revision != 0 || desiredRuntimeRevision == 0 {
			desiredRuntimeRevision = revision
		}
	}
	switch {
	case hasEngine && (se.runtimeRevision != desiredRuntimeRevision || se.builtForMode != "" && se.builtForMode != sess.Mode || engineSelectorStale(se, sess)):
		// Runtime publication can rebuild even an agent-bound session whose mode
		// is fixed. Its def-only factory path must preserve the durable configuration
		// or fail closed; it must never fall back to the deployment catalog.
		// CASE 1: the runtime revision or built mode differs. Rebuild through the
		// appropriate factory path, REPLACING the prior engine.
		// This runs only between turns (loadAndReopen drove the session idle and SetMode
		// is rejected mid-turn). The whole engineAndEnvironmentFor call is under the caller's
		// per-session runEntryMu, and buildAndRegisterSessionEngine re-checks s.runs[id]
		// UNDER s.mu before closing the displaced engine — that downstream check is the
		// AUTHORITATIVE use-after-close guard. This cheap pre-check is only an early-out so
		// an obviously-live session does not pay a wasted factory build.
		s.mu.Lock()
		st := s.runs[id]
		live := st != nil && st.run != nil
		s.mu.Unlock()
		if live {
			return nil, tool.Environment{}, "", fmt.Errorf("%w: cannot rebuild engine for session %q mid-run (mode change must be deferred to a turn boundary)", ErrInvalidArgument, id)
		}
		sel := storedProviderSelector(sess)
		profile := profileForSession(sess)
		rebuilt, err := s.rebuildSessionEngine(ctx, sess, sel, profile, sess.Mode)
		if err != nil {
			return nil, tool.Environment{}, "", err
		}
		se, hasEngine = rebuilt, true
		// The environment override may have been (re-)registered by the rebuild (no-fs).
		s.mu.Lock()
		envOverride, hasEnvOverride = s.sessionEnvironments[id]
		s.mu.Unlock()
	case !hasEngine && !s.needsRehydration(sess) && s.cfg.SessionEngine != nil &&
		(desiredRuntimeRevision != s.cfg.SharedEngineRevision || s.cfg.ModeNeedsEngine != nil && s.cfg.ModeNeedsEngine(sess.Mode)):
		// ADR 0353 (Scenario 3 implementation note): this branch needs no direct
		// edit for an agent-bound session either. needsRehydration(sess) is now
		// unconditionally true for one (AC3.4), so this case's own
		// !s.needsRehydration(sess) guard already excludes it before this promotion
		// could ever fire. Closed transitively, not by a direct guard here.
		// CASE 2: a DEFAULT-FS session that would otherwise ride the
		// shared engine, but its mode (plan) resolves a DIFFERENT model — promote it to a
		// per-session factory engine. A default-FS session has the empty selector + a real
		// workspace, so no environment override is registered (the run-entry seam builds it
		// from the shared factory below, unchanged).
		sel := storedProviderSelector(sess)
		promoted, err := s.buildAndRegisterSessionEngine(ctx, sess, sel, ProfileDefault, sess.Mode, false)
		if err != nil {
			return nil, tool.Environment{}, "", err
		}
		se, hasEngine = promoted, true
	}
	placementNeedsEngine := !hasEngine && !s.needsRehydration(sess) &&
		sess.EnvironmentRef.Kind != session.EnvKindNoFS &&
		governanceRoot != s.cfg.SharedEngineRoot
	if !hasEngine && (s.needsRehydration(sess) || placementNeedsEngine) {
		// RESTART REHYDRATION (issue #55): a
		// PERSISTED session that needed a PER-SESSION engine — a non-default
		// provider/model selector, OR the no-fs profile — has its engine + (for no-fs)
		// its environment override living only in process memory; after a restart both
		// are gone. Without rehydration the session would silently DEGRADE onto the
		// shared engine: a no-fs session would gain the wrong FS-capable tool surface,
		// and a selector session could run the wrong model. Rebuild the same engine
		// through the factory path used at creation, reading persisted selector and
		// profile labels.
		var err error
		se, err = s.rehydrateSession(ctx, sess)
		if err != nil {
			return nil, tool.Environment{}, "", err
		}
		hasEngine = true
		// Placement environments are never restored from the override registry;
		// every ordinary run reattaches a fresh provider binding below.
	}
	if hasEngine {
		engine = se.engine
	}
	if hasEnvOverride {
		// The override was authorized and namespace-matched before any engine
		// selection or factory call above could observe it. ACP buffer and no-FS
		// overrides are complete environments: the creator supplied the accurate ref
		// and the correct (possibly nil) CommandRunner. Use them directly; never guess
		// a ref, namespace, or runner from the override's presence.
		return engine, envOverride, governanceRoot, nil
	}
	env, err := modeScopedEnvironment(verifiedPlacement.Environment, sess.Mode)
	if err != nil {
		return nil, tool.Environment{}, "", err
	}
	return engine, env, governanceRoot, nil
}

// engineSelectorStale reports whether a registered engine was built for a
// different provider, model or effort than the session now stores, which is what
// a SetModel whose save did not complete, or another replica's switch, leaves
// behind. An agent-bound session's selector is fixed, and an engine that
// recorded no selector is never stale.
func engineSelectorStale(se *sessionEngine, sess *session.Session) bool {
	return se.builtFor != nil && sess.AgentDefinitionName == "" && *se.builtFor != storedProviderSelector(sess)
}

// modeScopedEnvironment rebinds env's workspace to the view for mode when the
// workspace implements ModeScopedWorkspace; any other environment is returned
// unchanged.
func modeScopedEnvironment(env tool.Environment, mode session.PermissionMode) (tool.Environment, error) {
	scoped, ok := env.Workspace().(ModeScopedWorkspace)
	if !ok {
		return env, nil
	}
	env, err := tool.NewEnvironment(env.Ref(), scoped.ForPermissionMode(mode), env.ReadLedger(), env.CommandRunner())
	if err != nil {
		return tool.Environment{}, fmt.Errorf("%w: bind mode-scoped workspace: %v", ErrConfig, err)
	}
	return env, nil
}

// sessionNeedsPerFactory reports whether a CreateSession with the given inputs
// must route through the per-session engine factory (rather than the shared
// engine fast path). It is the single expression behind needPerSession in
// createSession, extracted so createSession stays under the cyclomatic cap. The
// workspace is compared with the verified shared-engine policy root; a mismatch
// routes through the factory so children pin
// their resolver to the session root. This comparison is unconditional for
// filesystem-capable placements: a rootless shared deployment must not run a
// custom non-empty namespace with rootless policy collaborators. The
// DefaultModelPending arm (issue #262 review finding 1) routes EVERY
// zero-selector session through the factory when the shared engine booted
// with an unresolved intent-driven default model, so the per-session build
// resolves it at session-build time instead of freezing "".
func (s *Service) sessionNeedsPerFactory(sel ProviderSelector, specs []MCPServerSpec, profile SessionProfile, workspace string) bool {
	return s.cfg.SessionContextEngine != nil || sel != (ProviderSelector{}) || len(specs) > 0 || profile == ProfileNoFS ||
		s.cfg.DefaultModelPending || workspace != s.cfg.SharedEngineRoot
}

// needsRehydration reports whether a loaded session with no live per-session engine
// must rebuild one before running. Persisted profile/provider/model/reasoning labels,
// debug/learned-skill scope, and unresolved default-model intent drive this decision.
// Placement does not: engineAndEnvironmentFor always exactly reattaches EnvironmentRef,
// then separately compares the verified live root with SharedEngineRoot to decide whether
// placement affinity needs a per-session engine.
func (s *Service) needsRehydration(sess *session.Session) bool {
	return s.cfg.SessionContextEngine != nil || s.cfg.MCPBroker != nil || s.cfg.LearnedSkills != nil ||
		sess.Kind == session.SessionKindDebug ||
		sess.Profile == string(ProfileNoFS) ||
		sess.ProviderID != "" || sess.ModelID != "" ||
		sess.ReasoningEffort != "" ||
		s.cfg.DefaultModelPending ||
		s.sharedEngineExceeds(s.enforcedCapabilities(sess)) ||
		// ADR 0353 (AC3.4): an agent-bound session ALWAYS needs rehydration, even
		// with an empty selector, default profile, and no MCPBroker/LearnedSkills
		// configured — the deployment's default engine is never this session's
		// catalog. Without this clause, that "boring" configuration would leave
		// every other disjunct false and this method would silently return false,
		// letting engineAndEnvironmentFor fall through onto the shared engine
		// instead of failing closed in rehydrateSession below.
		sess.AgentDefinitionName != ""
}

// profileForSession reconstructs the tool-surface profile from server-owned durable
// state. The explicit profile label is primary; an exact no-FS EnvironmentRef also
// requires the no-FS catalog so profile metadata cannot widen its placement authority.
// No path, workspace emptiness, or current deployment default participates.
func profileForSession(sess *session.Session) SessionProfile {
	switch {
	case sess.Profile == string(ProfileNoFS):
		return ProfileNoFS
	case sess.Profile == "" && sess.EnvironmentRef.Kind == session.EnvKindNoFS:
		return ProfileNoFS
	default:
		return ProfileDefault
	}
}

// rehydrateSession rebuilds and registers the per-session engine for a persisted
// session whose in-memory registrations did not survive a process restart. It is
// called from the run-entry seam (StartRunContent) when needsRehydration is true
// and no per-session engine is registered.
//
// The rehydrated engine is built through the SAME SessionEngineFactory create
// used, reading the PERSISTED selector+profile+MODE back off the loaded session —
// so a selector session rebuilds on the SAME provider/model (not the default
// floor), a no-fs session rebuilds the no-FS catalog, and a session persisted with
// Mode=plan rebuilds on the PLAN model (restart-into-plan picks
// the plan slot, not the default). No client MCP is re-mounted (the client
// re-mounts via LoadSessionWithMCP; the server never stored the specs). It
// delegates the cap/lock/factory/register discipline to buildAndRegisterSessionEngine
// in FIRST-REGISTRATION-WINS mode (a concurrent rehydration losing the race keeps
// the winner's engine and tears its own down).
func (s *Service) rehydrateSession(ctx context.Context, sess *session.Session) (*sessionEngine, error) {
	return s.rehydrateSessionAs(ctx, sess, storedProviderSelector(sess), false)
}

// rehydrateSessionAs is rehydrateSession for a caller that builds the engine for a
// selector other than the stored one, or that replaces a registered engine (replace):
// SetModel and the run-entry rebuild use it, so they tolerate a recorded broker
// binding that no longer matches, as rehydration does, instead of refusing it.
func (s *Service) rehydrateSessionAs(ctx context.Context, sess *session.Session, sel ProviderSelector, replace bool) (*sessionEngine, error) {
	if sess.AgentDefinitionName != "" {
		// ADR 0353 (AC3.4): fail closed rather than rebuild an agent-bound
		// session's engine from the deployment's default catalog. Persisting the
		// def's own authority so this seam could safely rebuild the SAME
		// restricted catalog is deferred (issue #1796); until then, a lost
		// in-memory registration (restart, eviction) must refuse to resume,
		// never silently widen onto the shared/default engine.
		return nil, fmt.Errorf("%w: agent-bound session %q cannot be rehydrated (session-scoped agent identity does not persist its def's authority across restart)", ErrInvalidArgument, sess.ID)
	}
	if sess.Kind == session.SessionKindDebug {
		if sess.Profile != string(ProfileNoFS) || sess.EnvironmentRef.Kind != session.EnvKindNoFS || sess.Relationship.DebugTargetID == "" || sess.DebugTargetFingerprint == "" {
			return nil, fmt.Errorf("%w: persisted debug session %q has invalid no-fs metadata", ErrInvalidArgument, sess.ID)
		}
		if s.cfg.DebugSessionEngine == nil {
			return nil, fmt.Errorf("%w: persisted debug session %q cannot be rehydrated (no debug-session engine factory configured)", ErrInvalidArgument, sess.ID)
		}
	} else if s.cfg.SessionEngine == nil {
		// NEVER fall back to the shared engine: that is exactly the degradation
		// (no-fs escalation / wrong-model) this seam exists to prevent. A session
		// needing a per-session engine could only have been created with a factory
		// configured, so this is a deployment mis-wire.
		return nil, fmt.Errorf("%w: persisted session %q cannot be rehydrated (no session-engine factory configured)", ErrInvalidArgument, sess.ID)
	}
	// Reconstruct the selector + profile from the persisted inert labels. The
	// ProviderSelector type stays server-adapter-owned; the aggregate only carried
	// the two opaque strings.
	// Second-defense inference inside profileForSession: an empty persisted workspace
	// can only be a no-fs session (every FS path requires a non-empty workspace), so a
	// snapshot that predates the profile label still rehydrates as no-fs.
	profile := profileForSession(sess)
	// Rehydration reads the PERSISTED mode (sess.Mode) so a session that switched to
	// plan before the restart rebuilds on the plan model.
	//
	// Broker tools come back only when this process's broker still holds the
	// session's completed enrollment: the attachment opened for the recorded
	// binding carries that frozen catalogue, and its tool names equal the
	// session's recorded broker keys. That is the same session ID rebuilt in the
	// same process, as after a local close or an eviction, and it needs no new
	// listing. After a broker-process restart the recorded binding can never match,
	// so nothing is restored: exact-tool mode with no tools keeps ordinary prompts
	// usable while making the persisted broker names non-executable, until the
	// owner enrolls again. Rehydration never rebinds. The check and the install
	// share one brokerMu hold.
	unlock := s.brokerMu.lock(sess.ID)
	defer unlock()
	var tools []tool.Tool
	var names []string
	var adopt *localBrokerAttachment
	var ref brokercontract.WorkspaceEnrollmentRef
	if sess.Kind != session.SessionKindDebug {
		tools, names, ref, adopt = s.completedEnrollmentForRehydrate(ctx, sess)
	}
	se, err := s.buildAndRegisterSessionEngineBrokerLocked(ctx, sess, sel, profile, sess.Mode, replace, tools, names, true, adopt)
	if err == nil && adopt != nil {
		s.setEngineCompletedRef(sess.ID, se, ref)
	}
	var collision *WorkspaceEnrollmentCollisionError
	if adopt != nil && errors.As(err, &collision) {
		// A restored catalogue that collides with the session's other tools must
		// not stop the session from resuming; it resumes without broker tools.
		return s.buildAndRegisterSessionEngineBrokerLocked(ctx, sess, sel, profile, sess.Mode, replace, nil, nil, true, nil)
	}
	return se, err
}

// rebuildSessionEngine replaces the registered engine of sess with one built for
// sel. It tries the session's own broker attachment first, which keeps the broker
// tools of a live same-process session, and builds without broker tools, as
// rehydration does, only when the recorded binding cannot match (a restart or another
// replica's rebuild left an engine that never held the attachment).
func (s *Service) rebuildSessionEngine(ctx context.Context, sess *session.Session, sel ProviderSelector, profile SessionProfile, mode session.PermissionMode) (*sessionEngine, error) {
	se, err := s.buildAndRegisterSessionEngine(ctx, sess, sel, profile, mode, true)
	if err == nil || !errors.Is(err, ErrBrokerBindingMismatch) {
		return se, err
	}
	return s.rehydrateSessionAs(ctx, sess, sel, true)
}

// setEngineCompletedRef records on se the completed enrollment it was built with.
func (s *Service) setEngineCompletedRef(id session.SessionID, se *sessionEngine, ref brokercontract.WorkspaceEnrollmentRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionEngines[id] == se {
		se.completedRef = ref
	}
}

// completedEnrollmentForRehydrate returns the completed enrollment catalogue
// the session's broker attachment still holds, with that attachment for the
// caller to commit, or nothing. The caller holds brokerMu for sess. Any
// attachment it does not return is rolled back, so a mismatch leaves no
// logical session behind.
func (s *Service) completedEnrollmentForRehydrate(ctx context.Context, sess *session.Session) ([]tool.Tool, []string, brokercontract.WorkspaceEnrollmentRef, *localBrokerAttachment) {
	if s.cfg.MCPBroker == nil || sess.ExternalBinding == "" || sess.AgentDefinitionName != "" {
		return nil, nil, brokercontract.WorkspaceEnrollmentRef{}, nil
	}
	if _, pending := sess.PendingWorkspaceEnrollment(); pending {
		return nil, nil, brokercontract.WorkspaceEnrollmentRef{}, nil
	}
	recorded, present := sess.WorkspaceEnrollmentBrokerKeys()
	if !present {
		return nil, nil, brokercontract.WorkspaceEnrollmentRef{}, nil
	}
	local, err := s.openBrokerAttachment(ctx, sess.ID, sess.ExternalBinding, true)
	if err != nil {
		if !errors.Is(err, ErrBrokerBindingMismatch) {
			s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "MCP broker attachment unavailable while rehydrating a session; its broker tools are not restored", "session", string(sess.ID))
		}
		return nil, nil, brokercontract.WorkspaceEnrollmentRef{}, nil
	}
	if local == nil {
		return nil, nil, brokercontract.WorkspaceEnrollmentRef{}, nil
	}
	if reporter, ok := local.attachment.(brokercontract.CompletedEnrollmentAttachment); ok {
		if catalogue, completed := reporter.CompletedWorkspaceCatalogue(); completed && catalogue.Valid() && sameWorkspaceEnrollmentToolKeys(catalogue.ToolNames(), recorded) {
			return catalogue.Tools(), catalogue.ToolNames(), catalogue.Ref(), local
		}
	}
	s.rollbackBrokerAttachment(context.Background(), local)
	return nil, nil, brokercontract.WorkspaceEnrollmentRef{}, nil
}

// buildAndRegisterSessionEngine is the ONE shared build+cap-check+register+teardown
// path for a per-session engine — used by BOTH rehydrateSession (restart, issue #55)
// and the mode→model rebuild. It calls the
// SessionEngineFactory with the resolved selector/profile/MODE, stamps the result's
// BuiltForMode, and registers it under the same cap/lock discipline as createSession
// (cheap pre-check, build outside the lock, authoritative re-check + register under
// the lock). It never resolves a model itself — the factory owns that (composition).
//
// replace selects the registration semantics:
//   - replace=false (rehydration): FIRST-REGISTRATION-WINS. If a prior engine is
//     already registered for id (a concurrent rehydration won the race), keep it and
//     tear the freshly-built loser down so no MCP manager leaks.
//   - replace=true (mode-rebuild): REPLACE the prior engine. The authoritative
//     no-live-run check (CWE-362/416 use-after-close guard) is taken UNDER s.mu in the
//     SAME critical section as the swap: if a run became live for id between the cheap
//     pre-check and here (a concurrent StartRunContent racing the rebuild), the swap is
//     ABORTED and the freshly-built engine torn down — the in-use prior engine is NEVER
//     closed. Only on a clean swap (no live run) is the displaced prior engine's Close
//     invoked, and only AFTER it is unregistered, so no other goroutine can still read it.
//
// On ProfileNoFS it (re-)registers the no-fs workspace override under the SAME lock as
// the engine, the create-time discipline.
//
//nolint:gocyclo // Explicit validation, rebuild, broker, capacity, and rollback gates stay ordered.
func (s *Service) buildAndRegisterSessionEngine(ctx context.Context, sess *session.Session, sel ProviderSelector, profile SessionProfile, mode session.PermissionMode, replace bool, forkSource ...session.SessionID) (*sessionEngine, error) {
	return s.buildAndRegisterSessionEngineWithBrokerTools(ctx, sess, sel, profile, mode, replace, nil, nil, false, forkSource...)
}

func (s *Service) buildAndRegisterSessionEngineWithBrokerTools(ctx context.Context, sess *session.Session, sel ProviderSelector, profile SessionProfile, mode session.PermissionMode, replace bool, exactTools []tool.Tool, exactToolNames []string, useExactTools bool, forkSource ...session.SessionID) (*sessionEngine, error) {
	unlockBroker := s.brokerMu.lock(sess.ID)
	defer unlockBroker()
	return s.buildAndRegisterSessionEngineBrokerLocked(ctx, sess, sel, profile, mode, replace, exactTools, exactToolNames, useExactTools, nil, forkSource...)
}

// buildAndRegisterSessionEngineBrokerLocked is
// buildAndRegisterSessionEngineWithBrokerTools for a caller that already holds
// brokerMu for sess. adopt, when set, is an attachment the caller opened for
// the exact tools it passes; it is committed with the engine, or rolled back
// when the build does not register it.
//
//nolint:gocyclo // rehydration keeps validation, factory selection, broker, capacity, and rollback gates ordered; inherent.
func (s *Service) buildAndRegisterSessionEngineBrokerLocked(ctx context.Context, sess *session.Session, sel ProviderSelector, profile SessionProfile, mode session.PermissionMode, replace bool, exactTools []tool.Tool, exactToolNames []string, useExactTools bool, adopt *localBrokerAttachment, forkSource ...session.SessionID) (*sessionEngine, error) {
	id := sess.ID
	ctx = withExecutionCapabilities(ctx, s.enforcedCapabilities(sess))
	var brokerCommitted bool
	if adopt != nil {
		// Whatever returns before the engine registers must not leak the
		// attachment the caller opened.
		defer s.finalizeBrokerAttachment(adopt, &brokerCommitted)
	}
	// On replace we are swapping an existing registration, so the cap is not exceeded
	// (the slot is already counted); on a first build the pre-check rejects when full.
	if !replace && s.sessionEnginesFull() {
		return nil, fmt.Errorf("%w: %d", ErrTooManySessionEngines, s.cfg.MaxSessionEngines)
	}
	if useExactTools && exactToolNames != nil {
		if _, present := sess.WorkspaceEnrollmentBrokerKeys(); !present {
			return nil, fmt.Errorf("%w: workspace enrollment provenance is unavailable", ErrFailedPrecondition)
		}
	}
	var res SessionEngineResult
	var err error
	var broker *localBrokerAttachment
	// The session's original client-supplied MCP specs, if any: a rebuild must
	// carry them forward or client-provided MCP tools silently disappear (they
	// are otherwise threaded through only once, at session creation/load).
	s.mu.Lock()
	specs := s.clientMCPSpecs[id]
	s.mu.Unlock()
	if sess.AgentDefinitionName != "" {
		// ADR 0353: an agent-bound session's engine is built EXCLUSIVELY from its
		// own bound def's resolved catalog via AgentDefSessionEngine — never the
		// debug/exact-tools/broker machinery below. Its broker attachment
		// contributes only the gateway tools of the servers the definition
		// references (#2938): Fork/Clear pass a fresh successor's attachment
		// tools as exactTools, and a rebuild of a live registration reopens the
		// session's own committed attachment. rehydrateSession refuses an
		// agent-bound session outright (AC3.4), and rebuildGrantedAuthorizationEngine/
		// connectWorkspaceServicesLocked both reject one before reaching this
		// function (AC3.6). Runtime publication may rebuild a live registration,
		// whose fixed configuration must be validated rather than silently changed.
		// sess.Limits carries the session's own already-persisted (already
		// tighten-only clamped) value, mirroring how createPerSessionEngine
		// threads the request's raw Limits at create time — the factory does not
		// re-derive the def's ceiling from a bare zero Limits here. The session's
		// own bound governance root (ADR 0291) is attached to ctx so a
		// placement-aware extension (memory: project, AC2.5) can scope itself to
		// it instead of the deployment-wide cfg.Workspace — see
		// ContextWithAgentDefSessionRoot's docs.
		if s.cfg.AgentDefSessionEngine == nil {
			return nil, fmt.Errorf("%w: agent-bound session %q cannot be rebuilt (no agent-def session-engine factory configured)", ErrInvalidArgument, sess.ID)
		}
		gatewaySource := exactTools
		if !useExactTools && sess.ExternalBinding != "" && s.attachesBroker(true) {
			broker, err = s.openBrokerAttachment(ctx, id, sess.ExternalBinding, true)
			if err != nil {
				return nil, err
			}
			defer s.finalizeBrokerAttachment(broker, &brokerCommitted)
			gatewaySource = brokerTools(broker)
		}
		// The session keeps its authority across a rebuild, so offer only the
		// gateway tools it allows, not ones published since it was minted.
		if authority, bound := sess.BoundAuthority(); bound {
			gatewaySource = slices.DeleteFunc(slices.Clone(gatewaySource), func(t tool.Tool) bool {
				return !authority.CapabilitySet.AllowsTool(t.Spec().Name)
			})
		}
		workspace, workspaceErr := s.privateGovernanceRoot(ctx, sess)
		if workspaceErr != nil {
			return nil, workspaceErr
		}
		res, err = s.callAgentDefSessionEngine(ctx, sess.ID, sess.Owner, s.executionWorkspaceAcquirer(sess.Owner, sess.EnvironmentRef), sel, profile, workspace, mode, sess.Limits, sess.AgentDefinitionName, gatewaySource, forkSource...)
	} else if sess.Kind == session.SessionKindDebug {
		target, loadErr := s.cfg.Store.Load(ctx, sess.Relationship.DebugTargetID)
		if loadErr != nil || target == nil || sess.DebugTargetFingerprint == "" || !sess.Relationship.DebugTargetIncarnation.Valid() ||
			target.Incarnation() != sess.Relationship.DebugTargetIncarnation ||
			session.DebugTargetFingerprint(target) != sess.DebugTargetFingerprint ||
			s.cfg.OwnershipEnforced && session.PrincipalScopeHash(target.Owner) != session.PrincipalScopeHash(sess.Owner) ||
			s.authorizeSession(ctx, target) != nil {
			return nil, fmt.Errorf("%w: debug target is stale or inaccessible", ErrNotFound)
		}
		res, err = requireSessionEngine(s.cfg.DebugSessionEngine(ctx, sel, profile, mode, sess.Relationship.DebugTargetID, sess.DebugTargetFingerprint, target.Owner, sess.DebugMCPServers, sess.DebugMCPTools))
	} else if useExactTools {
		broker = adopt
		workspace, workspaceErr := s.privateGovernanceRoot(ctx, sess)
		if workspaceErr != nil {
			return nil, workspaceErr
		}
		res, err = s.callSessionEngine(ctx, sess.ID, sess.Owner.Clone(), s.executionWorkspaceAcquirer(sess.Owner, sess.EnvironmentRef), sel, specs, profile, workspace, mode, append([]tool.Tool(nil), exactTools...), exactToolNames, forkSource...)
	} else {
		broker, err = s.openBrokerAttachment(ctx, id, sess.ExternalBinding, true)
		if err != nil {
			return nil, err
		}
		defer s.finalizeBrokerAttachment(broker, &brokerCommitted)
		workspace, workspaceErr := s.privateGovernanceRoot(ctx, sess)
		if workspaceErr != nil {
			return nil, workspaceErr
		}
		res, err = s.callSessionEngine(ctx, sess.ID, sess.Owner.Clone(), s.executionWorkspaceAcquirer(sess.Owner, sess.EnvironmentRef), sel, specs, profile, workspace, mode, brokerTools(broker), nil, forkSource...)
	}
	if err != nil {
		return nil, fmt.Errorf("server: build session engine %q: %w", id, err)
	}
	closeCandidate := func() {
		if res.Close != nil {
			_ = res.Close()
		}
	}
	configured := *sess
	if sess.AgentDefinitionName != "" {
		limits := sess.Limits
		if res.Limits != nil {
			limits = *res.Limits
		}
		if replace {
			if res.BuiltForMode != sess.Mode || limits != sess.Limits ||
				res.ProviderID != sess.ProviderID || res.ModelID != sess.ModelID || res.RequestedReasoningEffort != sess.ReasoningEffort {
				err = errors.New("agent runtime contradicts fixed session configuration")
			}
		} else {
			// Only an unpublished successor can adopt newly tightened configuration.
			// Keep its inherited authority/ceiling, never the factory's fresh grant.
			err = configured.TightenConfiguration(res.BuiltForMode, limits)
			configured.ProviderID, configured.ModelID, configured.ReasoningEffort = res.ProviderID, res.ModelID, res.RequestedReasoningEffort
		}
		if err != nil {
			closeCandidate()
			return nil, fmt.Errorf("%w: %v", ErrFailedPrecondition, err)
		}
	}
	if useExactTools && exactToolNames != nil {
		if !sameWorkspaceEnrollmentToolKeys(exactToolNames, res.BrokerRegistrationKeys) {
			closeCandidate()
			return nil, fmt.Errorf("%w: workspace enrollment catalogue registration metadata is inconsistent", ErrFailedPrecondition)
		}
	}
	if priorBrokerKeys, present := sess.WorkspaceEnrollmentBrokerKeys(); present {
		if key, overlaps := workspaceEnrollmentRegistrationOverlap(priorBrokerKeys, sess.Authority.CapabilitySet.Tools, res.NonBrokerRegistrationKeys); overlaps {
			closeCandidate()
			return nil, &WorkspaceEnrollmentCollisionError{Key: key}
		}
	}
	se := &sessionEngine{
		engine:                   res.Engine,
		caps:                     res.Capabilities,
		providerID:               res.ProviderID,
		modelID:                  res.ModelID,
		reasoningEffort:          res.ReasoningEffort,
		requestedReasoningEffort: res.RequestedReasoningEffort,
		builtForMode:             res.BuiltForMode,
		builtFor:                 &sel,
		runtimeRevision:          res.RuntimeRevision,
		close:                    res.Close,
		lastUsed:                 s.cfg.Now(),
	}
	if replace {
		s.mu.Lock()
	} else {
		s.lockMakingEngineRoom()
	}
	prior, hadPrior := s.sessionEngines[id]
	if hadPrior && !replace {
		// FIRST-REGISTRATION-WINS: a concurrent rehydration (or load) won the race;
		// keep its engine, tear ours down so the loser leaks no MCP manager.
		s.mu.Unlock()
		closeCandidate()
		return prior, nil
	}
	if !replace && len(s.sessionEngines) >= s.cfg.MaxSessionEngines {
		s.mu.Unlock()
		closeCandidate()
		return nil, fmt.Errorf("%w: %d", ErrTooManySessionEngines, s.cfg.MaxSessionEngines)
	}
	if replace {
		// AUTHORITATIVE no-live-run check (use-after-close guard): a run that became
		// live for id since the cheap pre-check would still be reading the prior engine
		// (and its client MCP transport). Closing it now would tear that transport out
		// from under the in-flight run. A provisional entry owned by the serialized
		// run admission is not live yet and is exactly what this rebuild prepares.
		// A run PARKED for authorization (RunOutcomeAuthorizationPending) is the one
		// deliberate exception, mirroring registerPrepared's own carve-out: nothing
		// reads the engine while parked, and continueGrantedAuthorizationLocked needs
		// exactly this rebuild — with the freshly authenticated tool catalogue —
		// before it resumes that same parked call.
		st := s.runs[id]
		if st != nil && st.run != nil && st.run.Outcome() != agent.RunOutcomeAuthorizationPending {
			s.mu.Unlock()
			if se.close != nil {
				_ = se.close()
			}
			return nil, fmt.Errorf("%w: cannot rebuild engine for session %q mid-run (mode change must be deferred to a turn boundary)", ErrInvalidArgument, id)
		}
	}
	if sess.AgentDefinitionName != "" && !replace {
		*sess = configured
	}
	s.sessionEngines[id] = se
	if profile == ProfileNoFS && (s.placementBinder == nil || !sess.EnvironmentRef.Valid()) {
		// Re-register the no-fs environment override under the SAME lock as the engine
		// (the create-time discipline), so the run below — and every later run —
		// resolves its environment here and never consults the shared factory with the
		// empty root. It is a complete shell-less Environment with an honest nofs ref.
		// A selector session with a real workspace needs no override: the run-entry
		// seam builds its environment from the shared factory as usual.
		s.sessionEnvironments[id] = tool.MustEnvironment(sess.EnvironmentRef, nofs.New(), memledger.New(), nil)
	}
	s.mu.Unlock()
	if broker != nil {
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), engineCloseTimeout)
		commitErr := s.commitBrokerAttachment(commitCtx, id, broker)
		cancelCommit()
		if commitErr != nil {
			s.mu.Lock()
			if s.sessionEngines[id] == se {
				if replace && hadPrior {
					s.sessionEngines[id] = prior
				} else {
					delete(s.sessionEngines, id)
				}
				delete(s.sessionEnvironments, id)
			}
			s.mu.Unlock()
			if se.close != nil {
				_ = se.close()
			}
			return nil, fmt.Errorf("%w: %v", ErrInternal, commitErr)
		}
		brokerCommitted = true
	}
	// On a clean replace, free the displaced prior engine's MCP manager OUTSIDE the lock
	// (no I/O under the mutex). The under-lock check above proved no run was live AND the
	// new engine is now registered, so no goroutine can still read prior after this point.
	if replace && hadPrior && prior.close != nil {
		_ = prior.close()
	}
	return se, nil
}

// ProviderCapabilities reports the DEFAULT provider+model's multimodal input
// support, so a surface adapter can advertise it (e.g. ACP promptCapabilities) and
// loud-reject unsupported prompt content. It returns the composition-computed
// DefaultCapabilities — the catalog ∩ adapter INTERSECTION for the default
// provider+cfg.Model — NOT the bare engine.Capabilities() (adapter-only, which
// would over-advertise a model the adapter can transmit to but the catalog says
// cannot take image). This is the SAME value the CreateSessionResponse echoes for a
// default-engine session, so the ACP gate and the wire echo cannot disagree.
//
// ACP carries NO per-session provider/model selector (session/new passes only
// mcpServers, never a selector), so every ACP session rides the DEFAULT engine and
// the Agent's capture-once a.caps = svc.ProviderCapabilities() is correct for every
// ACP session. A per-session ACP capability gate is needed only if ACP gains a
// per-session selector.
func (s *Service) ProviderCapabilities() port.ProviderCapabilities {
	return s.cfg.DefaultCapabilities
}

// SessionCapabilities reports the resolved input capability (catalog ∩ adapter)
// for the session under id: the per-session engine's precomputed neutral caps when
// a per-session engine is registered (a non-default provider/model selector or
// client MCP), else the composition-computed DefaultCapabilities (the shared-engine
// path). The value was computed ONCE in composition (modelCapability) and stored;
// SessionCapabilities never recomputes it, so the wire echo cannot drift from the
// ListModels view. It backs the CreateSessionResponse.session_capabilities echo.
func (s *Service) SessionCapabilities(id session.SessionID) port.ProviderCapabilities {
	s.mu.Lock()
	se, ok := s.sessionEngines[id]
	s.mu.Unlock()
	if ok {
		return se.caps
	}
	return s.cfg.DefaultCapabilities
}

// sessionCapabilitiesFor resolves a loaded snapshot without requiring a
// per-session engine registration. Persisted selector labels are trusted session
// metadata; an exact composition resolver preserves their capability after restart.
func (s *Service) sessionCapabilitiesFor(sess *session.Session) port.ProviderCapabilities {
	if sess == nil {
		return s.cfg.DefaultCapabilities
	}
	s.mu.Lock()
	se, ok := s.sessionEngines[sess.ID]
	s.mu.Unlock()
	if ok && !engineSelectorStale(se, sess) {
		return se.caps
	}
	if s.cfg.ResolveCapabilities != nil && (sess.ProviderID != "" || sess.ModelID != "") {
		return s.cfg.ResolveCapabilities(sess.ProviderID, sess.ModelID, sess.Mode)
	}
	return s.cfg.DefaultCapabilities
}

func (s *Service) resolvedModelFor(sess *session.Session) ResolvedModel {
	if sess == nil {
		return s.cfg.DefaultResolvedModel
	}
	var rm ResolvedModel
	s.mu.Lock()
	se, ok := s.sessionEngines[sess.ID]
	s.mu.Unlock()
	// A cached engine built for another selector (a switch whose save failed, or
	// another replica's switch) does not describe the stored session.
	switch {
	case ok && !engineSelectorStale(se, sess):
		rm = s.resolveModelWindow(ResolvedModel{ProviderID: se.providerID, ModelID: se.modelID, ReasoningEffort: se.reasoningEffort, RequestedReasoningEffort: se.requestedReasoningEffort})
	case sess.AgentDefinitionName != "":
		rm = s.resolveModelWindow(ResolvedModel{ProviderID: sess.ProviderID, ModelID: sess.ModelID,
			ReasoningEffort:          s.appliedReasoningEffort(sess.ProviderID, sess.ModelID, sess.ReasoningEffort),
			RequestedReasoningEffort: sess.ReasoningEffort})
	case s.cfg.ResolveSessionModel != nil:
		rm = s.resolveModelWindow(s.cfg.ResolveSessionModel(ProviderSelector{ProviderID: sess.ProviderID, ModelID: sess.ModelID, ReasoningEffort: sess.ReasoningEffort}, sess.Mode))
	case sess.ProviderID != "" || sess.ModelID != "" || sess.ReasoningEffort != "":
		rm = s.resolveModelWindow(ResolvedModel{ProviderID: sess.ProviderID, ModelID: sess.ModelID, ReasoningEffort: sess.ReasoningEffort})
	default:
		rm = s.resolveModelWindow(s.cfg.DefaultResolvedModel)
	}
	// An agent-bound session's model and effort belong to its agent definition,
	// not to an explicit per-session override, so the override fields stay empty.
	if sess.AgentDefinitionName == "" {
		sel := storedProviderSelector(sess)
		rm.OverrideProviderID = sel.ProviderID
		rm.OverrideModelID = sel.ModelID
		rm.OverrideReasoningEffort = sel.ReasoningEffort
	}
	return rm
}

// appliedReasoningEffort is the effort a session that requests requested sends
// its model; see Config.AppliedReasoningEffort.
func (s *Service) appliedReasoningEffort(providerID, modelID, requested string) string {
	if requested == "" || s.cfg.AppliedReasoningEffort == nil {
		return ""
	}
	return s.cfg.AppliedReasoningEffort(providerID, modelID, requested)
}

func (s *Service) resolveModelWindow(rm ResolvedModel) ResolvedModel {
	if s.cfg.ResolveContextWindow != nil {
		rm.ContextWindow = s.cfg.ResolveContextWindow(rm.ProviderID, rm.ModelID)
	}
	return rm
}

// ResolvedModel reports the EFFECTIVE provider+model for an in-memory session engine
// registration, or the composition-computed shared-engine default when no registration
// exists. Snapshot-aware transport and run-entry paths use resolvedModelFor so persisted
// selector labels and mode-specific slots remain authoritative across restart.
//
// MODE→MODEL RE-EMIT: the identity is read from the REGISTERED
// per-session engine (se.providerID/se.modelID). After a plan↔execute switch
// triggers the run-entry rebuild (engineAndEnvironmentFor swaps the registered engine
// on the next StartRun), ResolvedModel AUTOMATICALLY returns the re-resolved model —
// no change here. The ORDERING is deliberate: a SetMode response echoes the
// still-CURRENT (pre-rebuild) model (the model is fixed per turn; the rebuild happens
// at the NEXT run-entry, not on the SetMode call itself), so a client reads the new
// model from GetSession or the next CreateSession-style echo AFTER the mode-changed
// turn begins — never mid-turn.
//
// The provider/model IDENTITY never recomputes within a single engine generation (the
// per-session-engine value was computed ONCE in composition; the default-path ids are
// the baked DefaultResolvedModel ids), so the wire echo cannot drift from the engine
// the session actually runs on. The ContextWindow SCALAR is resolved LIVE-FIRST at call
// time for BOTH branches via the injected Config.ResolveContextWindow (so a
// GetSession after the live model-catalog swap reflects the live window, not the
// curated-catalog floor a live-only model lacks) — mirroring the live-first modality
// input SessionCapabilities already consumes. The injected resolver is the ECHO
// resolver (echoWindowResolver): blocked discovery without positive exact metadata
// returns 0, whereas the engine always has a defensive 128k floor. A wired zero
// is authoritative even over a positive seed; a nil resolver retains the supplied
// value. Policy-admitted unknown windows echo 128k.
func (s *Service) ResolvedModel(id session.SessionID) ResolvedModel {
	s.mu.Lock()
	se, ok := s.sessionEngines[id]
	s.mu.Unlock()
	if ok {
		return s.resolveModelWindow(ResolvedModel{ProviderID: se.providerID, ModelID: se.modelID, ReasoningEffort: se.reasoningEffort, RequestedReasoningEffort: se.requestedReasoningEffort})
	}
	return s.resolveModelWindow(s.cfg.DefaultResolvedModel)
}

func (s *Service) awaitContextWindow(ctx context.Context, id session.SessionID) error {
	if s.cfg.AwaitContextWindow == nil {
		return nil
	}
	resolved := s.ResolvedModel(id)
	return s.cfg.AwaitContextWindow(ctx, resolved.ProviderID, resolved.ModelID)
}

// LookupRun returns the in-flight run for a session and true, or false if no
// run is currently registered for it.
func (s *Service) LookupRun(id session.SessionID) (*agent.Run, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.runs[id]
	if !ok || st.run == nil {
		return nil, false
	}
	return st.run, true
}

// IsLive reports whether a top-level Service run or an engine-owned delegation
// child is currently in flight in this process. The two registries share one
// predicate so stale reconciliation and every destructive maintenance path see
// the same process-local exclusion. Cross-process liveness is protected by the
// separately configured SessionLease.
func (s *Service) IsLive(id session.SessionID) bool {
	s.mu.Lock()
	_, topLevel := s.runs[id]
	s.mu.Unlock()
	return topLevel || s.cfg.SessionLiveness != nil && s.cfg.SessionLiveness.IsLive(id)
}

// steerPromoteGrace bounds the drain-grace promotedSteerRun waits for a
// just-terminal run's relay to FinishRun-deregister it —
// the promoted steer must not bounce off a liveness guard into the drop-and-ack
// path while the run's terminal relay drain is still completing. The value is
// conservatively long (2s) so a backlogged relay comfortably finishes; a run
// still registered when it lapses is genuinely in-flight (a busy run's relay
// drains continuously, so only a terminal-but-still-registered run can possibly
// deregister inside the grace).
const steerPromoteGrace = 2 * time.Second

// steerPromotePoll is the poll quantum awaitRunDeregister re-checks the
// registration between — short enough that the promoted entry sees the cleared
// registry promptly, long enough that s.mu is not hot-spun under the wait.
const steerPromotePoll = 20 * time.Millisecond

// awaitRunDeregister blocks until no run is registered for id (the in-flight
// registry observation StartRunContent's liveness guards read), the grace
// lapses, or ctx is cancelled, returning true when the registry cleared. It is
// a pure registry OBSERVATION (poll, never mutation): it never abandons or
// re-homes a live run's session — the only safe read that lets the promoted
// steer wait out a terminal-but-still-draining run without racing it.
func (s *Service) awaitRunDeregister(ctx context.Context, id session.SessionID, grace time.Duration) bool {
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	tick := time.NewTicker(steerPromotePoll)
	defer tick.Stop()
	for {
		if !s.IsLive(id) {
			return true
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// finishedRunStillRegistered reports whether a run is registered for id whose
// outcome is already published and is not an authorization park: it has finished
// and only its relay has not yet deregistered it.
func (s *Service) finishedRunStillRegistered(id session.SessionID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.runs[id]
	if !ok || st.run == nil {
		return false
	}
	switch st.run.Outcome() {
	case agent.RunOutcomeUnknown, agent.RunOutcomeAuthorizationPending:
		return false
	}
	return true
}

// approveLiveRun routes an in-stream verdict through the Service-owned lease gate.
// The service mutex orders the approval with renewal-loss invalidation; a surfaced
// child ask is still addressed through its parent run's approval router.
func (s *Service) approveLiveRun(id session.SessionID, target *agent.Run, askID string, verdict session.ApprovalVerdict, expectedRunID string) error {
	return s.resolveLiveRun(id, target, agent.ApprovalResolution{AskID: askID, Verdict: verdict}, expectedRunID)
}

func (s *Service) resolveLiveRun(id session.SessionID, target *agent.Run, resolution agent.ApprovalResolution, expectedRunID string) error {
	if s.draining.Load() {
		return fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st == nil {
		return ErrNoActiveRun
	}
	return s.resolveRunState(id, st, target, resolution, expectedRunID)
}

// approveRunState crosses the persistence barrier for the runState captured by
// approveLiveRun, then proves that exact state is still registered before it
// signals the run. The explicit captured state keeps the post-barrier registry
// identity proof in one place.
func (s *Service) approveRunState(id session.SessionID, st *runState, target *agent.Run, askID string, verdict session.ApprovalVerdict, expectedRunID string) error {
	return s.resolveRunState(id, st, target, agent.ApprovalResolution{AskID: askID, Verdict: verdict}, expectedRunID)
}

func (s *Service) resolveRunState(id session.SessionID, st *runState, target *agent.Run, resolution agent.ApprovalResolution, expectedRunID string) error {
	// Persist and a control signal must be one ordered transaction. Persist takes
	// persistMu before revalidating under s.mu, so retain that lock order here.
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[id] != st || st.run == nil || st.run != target || st.cancelling {
		return ErrNoActiveRun
	}
	if s.cfg.SessionLease != nil && !s.leaseDisabled {
		h := s.heldLeases[id]
		if h == nil || !h.valid || h.ctx.Err() != nil {
			return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
		}
	}
	if err := checkExpectedRun(expectedRunID, target.RunID()); err != nil {
		return err
	}
	if st.acceptedApproval != nil && st.acceptedApproval.AskID == resolution.AskID {
		if *st.acceptedApproval == resolution {
			return nil
		}
		return fmt.Errorf("%w: ask was already resolved", agent.ErrApprovalNotPending)
	}
	if err := submitInStreamApproval(target, resolution, st.serverOwnedPlanContinuation); err != nil {
		return err
	}
	// Set only after atomic validation+submission succeeds. If permission.ask is
	// still buffered, its relay observes this marker and skips the stale snapshot.
	st.resolvedAskID = resolution.AskID
	st.acceptedApproval = &resolution
	return nil
}

// submitInStreamApproval keeps the opted-in plan gate on ResolvePlanAsk while
// preserving the exact review identity required by guardrail-scoped approvals.
func submitInStreamApproval(target *agent.Run, resolution agent.ApprovalResolution, serverOwnedPlanContinuation bool) error {
	if !serverOwnedPlanContinuation || resolution.ReviewID != "" || resolution.Kind != "" {
		return target.ResolveApproval(resolution)
	}
	// Ordinary root and surfaced child asks retain their in-stream path. A plan
	// ask stays pending for the strict run-and-ask control.
	if !validRunAskVerdict(resolution.Verdict) {
		return agent.ErrApprovalGrantIneligible
	}
	switch target.ResolveOrdinaryAsk(resolution.AskID, resolution.Verdict) {
	case agent.AskResolutionPlanOriginated:
		return ErrPlanResolutionRequired
	case agent.AskResolutionNotPending:
		return agent.ErrApprovalNotPending
	case agent.AskResolutionResolved:
		return nil
	default:
		return agent.ErrApprovalNotPending
	}
}

// Approve resolves the paused permission ask on the session's in-flight run with
// the client's three-way verdict (deny / allow-once / allow-always).
//
// SAME-PROCESS path FIRST: a live registered run resolves the ask over its
// in-memory channel while this process still holds the session lease. On a
// LookupRun MISS — typically the
// process that parked the ask died and a different process now serves the Approve —
// it falls to resumeFromAwaiting: if the persisted session is
// in StateAwaiting it loads the snapshot, rebuilds the engine, re-enters the loop AT
// the ask, applies the verdict, and drives to completion; the caller relays the
// returned run's events (the resumed run is registered like any other). A
// non-awaiting (idle/completed/cancelled/failed) session stays terminal and yields
// ErrNoActiveRun; an unknown session yields ErrNotFound. The returned run, when
// non-nil, is the resumed run the wire adapter must drain + FinishRun.
func (s *Service) Approve(ctx context.Context, id session.SessionID, askID string, verdict session.ApprovalVerdict) error {
	_, err := s.ApproveRun(ctx, id, askID, verdict, "")
	return err
}

// ApproveRun is Approve plus the resumed *agent.Run handle.
// On the SAME-PROCESS path (a live registered run) it resolves the ask over the
// channel and returns (nil, nil): there is no new run, the existing relay delivers
// the verdict's effects. On the rehydrate path (no live run, the session is
// awaiting) it returns the freshly-registered resumed run so the caller can relay
// its events and FinishRun it after the drain. A nil run with a nil error means "the
// same-process channel handled it; keep relaying the existing stream".
//
// CONCURRENCY: two Approves for the SAME awaiting session that both MISS the live-run
// fast path must NOT both spawn a resumed run (Engine.ResumeApproval spawns the
// driving goroutine immediately, so the pending tool would execute twice). The resume
// decision is therefore serialized per session via s.resumeMu: under the per-session
// lock the loser re-checks LookupRun, sees the winner's now-registered run, and
// routes its verdict to that run's channel (the same-process path) — the pending tool
// runs EXACTLY ONCE. The common live-run case takes the service lock only long
// enough to order approval against lease-loss invalidation.
//
// WIRE EXPOSURE: no wire route calls Approve/ApproveRun; their callers are
// in-process tests. resumeFromAwaiting is still reached from the wire through
// ApprovePlan (gRPC ApprovePlan, HTTP POST /v1/sessions/{id}/plan:approve), which
// relays the continuation run. Converse resolves only its own live run. Client ask
// approval goes through gRPC ResolveRunAsk and HTTP POST
// /v1/sessions/{id}/controls/resolve-ask → Service.ResolveRunAsk →
// resolvePersistedRunAsk, the acknowledgement-only, Service-owned transition above.
func (s *Service) ApproveRun(ctx context.Context, id session.SessionID, askID string, verdict session.ApprovalVerdict, expectedRunID string) (*agent.Run, error) {
	return s.ResolveApprovalRun(ctx, id, agent.ApprovalResolution{AskID: askID, Verdict: verdict}, expectedRunID)
}

// ResolveApprovalRun atomically validates guardrail purpose and review identity
// before submitting a verdict. Validation failures leave the pending hold intact.
func (s *Service) ResolveApprovalRun(ctx context.Context, id session.SessionID, resolution agent.ApprovalResolution, expectedRunID string) (*agent.Run, error) {
	generation := s.captureRunEntryGeneration(id)
	if s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	// Authorize before reading the in-memory registry: a mismatch must be
	// indistinguishable from a missing handle and cannot signal a live run.
	if _, err := s.GetSession(ctx, id); err != nil {
		return nil, err
	}
	// Fast path: resolve a live local ask only while this process still owns its
	// session mutation capability. Keep the service lock through the registry
	// resolution so lease-loss invalidation and approval are ordered: whichever
	// wins the lock wins, and a verdict can never enter after declared loss.
	s.mu.Lock()
	if err := s.validateRunEntryGenerationLocked(id, generation); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	st, ok := s.runs[id]
	if ok {
		if st.cancelling {
			s.mu.Unlock()
			return nil, ErrNoActiveRun
		}
		if st.run == nil {
			resumeAdmission := st.resumeAdmission
			s.mu.Unlock()
			if resumeAdmission {
				return s.resumeFromAwaiting(ctx, id, resolution, expectedRunID, generation)
			}
			return nil, ErrNoActiveRun
		}
		run := st.run
		s.mu.Unlock()
		// Compare against and signal the run that would ACTUALLY receive the
		// verdict. approveLiveRun revalidates the registry + lease after crossing
		// the awaiting-persistence barrier.
		if err := s.resolveLiveRun(id, run, resolution, expectedRunID); err != nil {
			return nil, err
		}
		return nil, nil
	}
	s.mu.Unlock()
	return s.resumeFromAwaiting(ctx, id, resolution, expectedRunID, generation)
}

// validateAwaitingResume is resumeFromAwaiting's exact-run/ask proof, run on
// the preflight snapshot and again on the aggregate adopted under the lease.
func (s *Service) validateAwaitingResume(sess *session.Session, resolution agent.ApprovalResolution, expectedRunID string) error {
	if err := s.validatePersistedWorkspace(sess); err != nil {
		return err
	}
	// On this path the persisted session IS the run — it parked awaiting the ask
	// and no live *agent.Run exists — so the stored id is the authoritative answer
	// to "which run would this verdict resolve?".
	if err := checkExpectedRun(expectedRunID, sess.RunID()); err != nil {
		return err
	}
	if sess.State != session.StateAwaiting {
		// Awaiting is the only resumable non-terminal state. Everything else stays
		// stranded-for-Approve (last-write-wins / nothing to resume).
		return ErrNoActiveRun
	}
	pending, ok := sess.PendingAsk()
	if !ok || pending.AskID != resolution.AskID {
		return fmt.Errorf("%w: ask is unknown, stale, or already resolved", agent.ErrApprovalNotPending)
	}
	return agent.ValidateApprovalResolution(pending, resolution)
}

// resumeFromAwaiting is the service half of the fourth (awaiting-only) run-entry
// seam: it handles an Approve/Deny against a session whose process died while parked
// awaiting approval. It loads the persisted session and:
//
//   - if a run got registered after the fast-path miss (a concurrent resume won) →
//     route the verdict to that run's channel and return (nil, nil) (same-process);
//   - if the session is unknown → ErrNotFound (via the store load);
//   - if the session is NOT in StateAwaiting → ErrNoActiveRun (awaiting is the ONLY
//     non-terminal resumable state; idle/completed/cancelled/failed
//     stay terminal, so a stale Approve cannot resurrect them);
//   - if awaiting → rebuild the engine + workspace (the SAME engineAndEnvironmentFor
//     the prompt path uses, so the two cannot drift), call Engine.ResumeApproval to
//     re-enter the loop AT the ask, register the resumed run, and return it.
//
// The whole sequence runs under the per-session resume lock (s.resumeMu) so the
// LookupRun-recheck → ResumeApproval → register decision is ATOMIC per session: a
// concurrent caller blocks on the lock and, on acquiring it, takes the same-process
// branch above instead of spawning a second run (spawn-then-cancel would be unsafe —
// the loser goroutine could execute the tool before a Cancel landed). Registration
// mirrors rehydrateSession's loser-teardown/MaxSessionEngines guard via
// engineAndEnvironmentFor; the resumed run is registered into s.runs like any other so
// a concurrent Cancel/Approve reaches it and FinishRun cleans it up.
func (s *Service) resumeFromAwaiting(
	ctx context.Context,
	id session.SessionID,
	resolution agent.ApprovalResolution,
	expectedRunID string,
	generation runEntryGeneration,
) (*agent.Run, error) {
	return reenterAfterExecutorReplacement(ctx, s, id, func() (*agent.Run, error) {
		return s.resumeFromAwaitingOnce(ctx, id, resolution, expectedRunID, generation)
	})
}

//nolint:gocyclo // Approval resume keeps generation, lock ordering, lease, and exact-once launch in one transaction.
func (s *Service) resumeFromAwaitingOnce(
	ctx context.Context,
	id session.SessionID,
	resolution agent.ApprovalResolution,
	expectedRunID string,
	generation runEntryGeneration,
) (*agent.Run, error) {
	if s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	unlock := s.resumeMu.lock(id)
	defer unlock()
	entryUnlock := s.runEntryMu.lock(id)
	defer entryUnlock()
	if err := s.validateRunEntryGeneration(id, generation); err != nil {
		return nil, err
	}

	// Re-check under the locks: a concurrent resume that won the race has registered a
	// live run. Route this verdict only while its local lease capability remains
	// valid, using the same service-lock ordering as ApproveRun's fast path.
	s.mu.Lock()
	st, ok := s.runs[id]
	if ok {
		run := st.approvalRun()
		s.mu.Unlock()
		if run == nil {
			return nil, ErrNoActiveRun
		}
		if err := s.resolveLiveRun(id, run, resolution, expectedRunID); err != nil {
			return nil, err
		}
		return nil, nil
	}
	s.mu.Unlock()

	// Note: engineAndEnvironmentFor's mode→model rebuild (CASE 1) is a
	// NO-OP here. SetMode is rejected from StateAwaiting by the aggregate, so a parked
	// session's Mode cannot have changed since its engine was built — se.builtForMode ==
	// sess.Mode always holds, and the stale-mode branch never fires. (A restart-parked
	// awaiting session is rehydrated on its persisted Mode first, so the rebuilt engine's
	// builtForMode matches too.) The model is fixed for the resumed turn.

	// GetSession (read-only snapshot load): ErrNotFound for an unknown session. We do
	// NOT use loadAndReopen here — its job is to drive completed/cancelled/failed back
	// to idle for a NEW prompt, exactly the terminal states this seam must REJECT.
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.validateAwaitingResume(sess, resolution, expectedRunID); err != nil {
		return nil, err
	}
	st, admissionParent, err := s.beginRunAdmission(ctx, id, sess, true)
	if err != nil {
		return nil, err
	}
	promoted := false
	defer s.cleanupRunAdmission(id, st, &promoted)
	// Cross-process single-writer gate: the resumed run is a
	// run-entry like any other, so it acquires the session lease too — a competing
	// process that took over this evicted session must refuse the resume.
	if err := s.acquireLease(admissionParent, id); err != nil {
		return nil, err
	}
	admissionCtx, stopAdmission, leaseHeld := s.mutationLeaseContext(admissionParent, id)
	defer func() {
		if !promoted {
			stopAdmission()
		}
	}()
	ctx = admissionCtx
	// The pre-lease snapshot was a preflight: a peer may have resumed, cancelled,
	// or recovered the pending turn while this request waited for the lease.
	if sess, err = s.adoptLeasedSession(ctx, id, st, sess); err != nil {
		return nil, err
	}
	if err := s.validateAwaitingResume(sess, resolution, expectedRunID); err != nil {
		return nil, err
	}
	if err := s.attachLiveInstructions(sess, true); err != nil {
		return nil, err
	}
	engine, env, governanceRoot, err := s.engineAndEnvironmentFor(ctx, sess)
	if err != nil {
		return nil, err
	}
	if err := s.awaitContextWindow(ctx, id); err != nil {
		return nil, err
	}
	if !leaseHeld() {
		return nil, fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	env, err = s.acquireExecution(ctx, st, sess, sess.RunID(), env)
	if err != nil {
		return nil, err
	}
	ctx = s.rootedRunContext(ctx, sess, governanceRoot)
	st.persistMu.Lock()
	accepted := resolution
	st.acceptedApproval = &accepted
	st.persistMu.Unlock()
	run, err := s.promoteRunAdmission(id, st, stopAdmission, func() *agent.Run {
		return engine.ResumeApproval(ctx, sess, env, resolution.AskID, resolution.Verdict)
	})
	if err != nil {
		st.persistMu.Lock()
		st.acceptedApproval = nil
		st.persistMu.Unlock()
		return nil, err
	}
	promoted = true
	s.startExecutionRenewal(id, st, run)
	return run, nil
}

// ApprovePlan is the atomic plan-approval RPC (issue #206). It resolves
// a parked PLAN-ORIGINATED permission ask (a PresentPlan call surfaced in plan
// mode) and — on an ALLOW verdict — starts a FRESH continuation run carrying the
// harness proceed message, streaming BOTH runs' events on the one returned
// channel. It composes EXISTING seams and adds NO new engine machinery:
//
//  1. A live run for the session is rejected (ErrNotAwaitingPlan → 409): an
//     approve mid-run must use the Converse ResumeApproval frame, not this RPC.
//  2. The session is loaded and must be StateAwaiting on a PLAN-ORIGINATED ask
//     (sess.PendingAsk().Origin() == AskOriginPlan); anything else is
//     ErrNotAwaitingPlan. An unknown session is ErrNotFound (via GetSession).
//  3. targetMode → verdict: ModeDefault → VerdictAllowOnce (flip to default),
//     ModeAccept → VerdictAllowAlways (flip to accept-edits), ModePlan/zero →
//     VerdictDeny (iterate, no flip, no continuation run).
//  4. resumeFromAwaiting re-enters the loop AT the ask: Engine.ResumeApproval
//     applies the verdict, the allow paths set r.planApprovedTarget, the run
//     terminates StopPlanApproved, and terminateComplete flips the session mode
//     at the terminal boundary. (The deny path synthesises a deny result and the
//     loop CONTINUES in plan mode — but since this is a fresh resumed run with no
//     further model turns scripted, it ends at StopPlanApproved-less terminal;
//     the session stays in plan mode for the next prompt.)
//  5. ATOMIC CONTINUATION (allow paths only): after the resumed run drains, a
//     FRESH run is started via the SAME StartRunContent path (loadAndReopen →
//     engineAndEnvironmentFor CASE 1 rebuild picks up the FLIPPED mode → execute
//     model) carrying the proceed message agent.PlanApprovedProceedText + an
//     optional operator note. Both runs' events are relayed on the returned
//     channel. On deny, NO continuation run starts (the session stays in plan
//     mode; the model re-plans on the next prompt).
//
// The returned channel carries the MERGED event stream of the resumed run and
// (on allow) the continuation run, closing once both have ended. Every event is
// appended to the durable event log before it is sent on the channel, on a
// cancel-detached copy of ctx (which keeps the caller's identity), so the caller
// must not append them again. The caller (gRPC/HTTP relay) owns the wire
// discipline: skip the log-only kinds on the client wire, Persist on
// EvPermissionAsk, and — critically — CANCEL ctx on a send error / client
// disconnect so this method's
// internal ctx-watcher cancels the LIVE run (the run is registered in s.runs
// like any other; this method deregisters it after drain). The caller MUST
// cancel the passed ctx once it stops draining, or the run can wedge behind a
// dead relay (mirrors the run.Cancel() the live relays call on disconnect).
func (s *Service) ApprovePlan(ctx context.Context, id session.SessionID, targetMode session.PermissionMode, note string) (<-chan session.Event, error) {
	generation := s.captureRunEntryGeneration(id)
	return s.approvePlan(ctx, id, targetMode, note, generation)
}

// approvePlan runs the plan-approval resume and its continuation. It appends
// the merged stream to the durable log itself, and holds the session lease
// (Config.LeaseReleaseWhenIdle) from before the resume until both runs have
// settled and their last event is appended: the release that the resumed run's
// settle asks for between the two runs waits for the hold.
func (s *Service) approvePlan(ctx context.Context, id session.SessionID, targetMode session.PermissionMode, note string, generation runEntryGeneration) (<-chan session.Event, error) {
	if s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	// Authorize and load before reading the in-memory registry. A foreign caller
	// must not learn that a run exists or trigger any live-run side effect.
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	// (1) A live run means an approve-mid-run: reject. The operator must use the
	// Converse ResumeApproval frame for a live run, not this atomic RPC.
	if _, ok := s.LookupRun(id); ok {
		return nil, fmt.Errorf("%w: session %q has a live run (use the Converse resume_approval frame for an in-flight run)", ErrNotAwaitingPlan, id)
	}
	// (2) Validate the plan-originated precondition and read the askID from the
	// authorized snapshot. resumeFromAwaiting reloads and revalidates under the
	// admission locks before any work can start.
	if sess.State != session.StateAwaiting {
		return nil, fmt.Errorf("%w: session %q is in state %q, not awaiting", ErrNotAwaitingPlan, id, sess.State)
	}
	ask, ok := sess.PendingAsk()
	if !ok || ask.Origin != session.ApprovalOriginPlan {
		return nil, fmt.Errorf("%w: session %q is not awaiting a plan-approval ask", ErrNotAwaitingPlan, id)
	}
	// (3) targetMode → verdict. Plan approval can flip only to default or
	// accept-edits; refuse auto/yolo rather than silently treating them as deny.
	if targetMode == session.ModeAuto || targetMode == session.ModeYolo {
		return nil, fmt.Errorf("%w: plan approval cannot switch to mode %q; approve into default or accept-edits, then change the mode with SetMode", ErrInvalidArgument, targetMode)
	}
	verdict, allowContinuation := planVerdictForMode(targetMode)

	// The merged event channel. Buffered to match a Run's own buffer (64) so a
	// momentarily-slow relay does not block the producer; the relay drains it.
	out := make(chan session.Event, 64)

	// (4) Resume the awaiting run (registered in s.runs by resumeFromAwaiting).
	// The askID is read off the snapshot above; resumeFromAwaiting re-validates
	// state under its resumeMu lock, so a concurrent resume that won the race
	// returns (nil, nil) — handled below (no run to drain).
	// ApprovePlan is an atomic RPC addressed at the session, not at a run: the
	// caller approves THE PLAN this session is parked on, and the askID is read
	// off the snapshot rather than supplied. There is no caller expectation to
	// enforce, so it passes no expected run id.
	hold := s.holdLease(id)
	resumed, rerr := s.resumeFromAwaiting(ctx, id, agent.ApprovalResolution{AskID: ask.AskID, Verdict: verdict}, "", generation)
	if rerr != nil {
		// Ending the hold releases nothing by itself: a resume that loses to a
		// concurrent ApprovePlan leaves the winner's lease alone, and a failed
		// admission keeps the lease it took, like any other run entry.
		hold.end()
		return nil, rerr
	}

	go func() {
		defer close(out)
		// Ends after the last append and before the channel closes, so the
		// release the settled runs asked for runs once nothing is left to record.
		defer hold.end()
		recorder := NewRunEventRecorder(context.WithoutCancel(ctx), s, id)
		// (4a) Drain the resumed run. On the same-process channel path
		// (resumeFromAwaiting returned nil — a concurrent Approve routed the
		// verdict to an existing live run), there is nothing to relay here.
		var resumedStop session.StopReason
		if resumed != nil {
			resumedStop = s.forwardRunEvents(ctx, id, resumed, out, recorder)
			recorder.Close()
			s.FinishRun(id, resumed)
		}
		// (5) Atomic continuation (allow paths only). A deny leaves the session
		// in plan mode with no continuation run — the model re-plans on the next
		// prompt. Only continue when the resumed run ended at StopPlanApproved
		// (the plan-approval clean terminal that flips the mode); a non-allow
		// terminal (cancel/error) is surfaced honestly and no continuation runs.
		if !allowContinuation || resumedStop != session.StopPlanApproved {
			return
		}
		proceed := agent.PlanApprovedProceedText
		if note != "" {
			proceed = proceed + "\n\nOperator note: " + note
		}
		// (5a) Start the continuation run via the SAME path StartRunContent uses
		// (loadAndReopen → engineAndEnvironmentFor CASE 1 rebuild on the flipped
		// mode → execute model). The StopPlanApproved-completed session is
		// reopened to idle by loadAndReopen.
		if hook := s.beforeApprovePlanContinuationStart; hook != nil {
			hook()
		}
		cont, cerr := s.startRunContent(ctx, id, proceed, nil, runPurposeChat, generation, false, false)
		if cerr != nil {
			// Surface the continuation-launch failure honestly on the stream as a
			// synthetic terminal result so the relay's client sees a terminal
			// (never a silent close). This mirrors how the engine surfaces a run-
			// entry failure: an EvResult with StopError.
			// Service-layer failures have conservative unknown retry metadata; only
			// provider failures classified by the loop carry a disposition.
			res := &session.ResultPayload{
				Stop:  session.StopError,
				Error: "continuation run failed to start: " + cerr.Error(),
			}
			failed := session.Event{Type: session.EvResult, Result: res}
			recorder.Observe(failed)
			out <- failed
			return
		}
		s.forwardRunEvents(ctx, id, cont, out, recorder)
		recorder.Close()
		s.FinishRun(id, cont)
	}()

	return out, nil
}

// forwardRunEvents drains run's Events() into out until the channel closes,
// returning the terminal StopReason (empty if none). It watches ctx: when ctx
// is cancelled (the relay stopped draining — client disconnect or a send-error
// cancel) it cancels the LIVE run so the producer unwedges and the run's
// terminal EvResult is emitted before close. It appends each event it forwards
// to the durable log through recorder, before forwarding it, so the log never
// trails what the client saw. It does NOT Persist / log-only-filter — those are
// the RELAY's discipline (the caller of ApprovePlan owns the wire). It registers
// nothing (the run is already registered by its producer).
func (s *Service) forwardRunEvents(ctx context.Context, id session.SessionID, run *agent.Run, out chan<- session.Event, recorder *RunEventRecorder) session.StopReason {
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			s.cancelRegisteredRun(id, run)
		case <-stopWatch:
		}
	}()
	defer close(stopWatch)
	var stop session.StopReason
	for ev := range run.Events() {
		// Non-blocking forward with ctx-awareness: if the relay has stopped
		// draining (out would block), drop the event rather than wedging the
		// producer — the run is already being cancelled by the ctx-watcher above,
		// which will end it and close Events(). This mirrors the live relays'
		// drain-to-discard after a dead client.
		recorder.Observe(ev)
		select {
		case out <- ev:
		case <-ctx.Done():
			// Keep draining Events() to completion without forwarding so the run
			// goroutine can exit; the ctx-watcher already cancelled it.
			for range run.Events() {
			}
		}
		if ev.Type == session.EvResult && ev.Result != nil {
			stop = ev.Result.Stop
		}
	}
	return stop
}

// planVerdictForMode maps an ApprovePlan target_mode to the session verdict and
// whether an atomic continuation run should follow. ModeDefault → allow-once
// (flip to default); ModeAccept → allow-always (flip to accept-edits);
// ModePlan/zero → deny (iterate, no flip, no continuation). This mirrors the
// engine's surfacePlanAsk verdict tail (engine/agent/dispatch.go) so the
// target_mode the operator picks drives the EXACT mode the session lands in.
func planVerdictForMode(m session.PermissionMode) (verdict session.ApprovalVerdict, allowContinuation bool) {
	switch m {
	case session.ModeAccept:
		return session.VerdictAllowAlways, true
	case session.ModeDefault:
		return session.VerdictAllowOnce, true
	default:
		// ModePlan / zero-value: deny — the operator asked to iterate; no flip,
		// no continuation run.
		return session.VerdictDeny, false
	}
}

// Cancel cancels the session's in-flight run. Store fallback: ErrNotFound when
// the session is unknown, ErrNoActiveRun when it exists only in the store with
// no live run (unlike Approve, Cancel never resumes a persisted awaiting run).
func (s *Service) Cancel(ctx context.Context, id session.SessionID, expectedRunID string) error {
	// Authorize before reading the in-memory registry: cancellation is a live
	// signal and a foreign request must be absence-equivalent.
	if _, err := s.GetSession(ctx, id); err != nil {
		return err
	}
	s.mu.Lock()
	st := s.runs[id]
	if st != nil && st.run != nil {
		run := st.run
		s.mu.Unlock()
		return s.cancelLiveRun(id, run, expectedRunID)
	}
	s.mu.Unlock()
	return s.noActiveRun(ctx, id)
}

// cancelLiveRun orders a cancellation signal against permission-ask
// persistence. It is shared by unary and stream controls so a detached run can
// never resume its aggregate while the relay snapshots StateAwaiting.
func (s *Service) cancelLiveRun(id session.SessionID, target *agent.Run, expectedRunID string) error {
	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st == nil {
		return ErrNoActiveRun
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[id] != st || st.run == nil || st.run != target || st.cancelling {
		return ErrNoActiveRun
	}
	if s.cfg.SessionLease != nil && !s.leaseDisabled {
		h := s.heldLeases[id]
		if h == nil || !h.valid || h.ctx.Err() != nil {
			return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
		}
	}
	if err := checkExpectedRun(expectedRunID, target.RunID()); err != nil {
		return err
	}
	// Set before waking the run. Any permission.ask already in the event buffer
	// is historical once cancellation wins and must not trigger an awaiting save.
	st.cancelSignaled = true
	target.Cancel()
	return nil
}

// cancelRegisteredRunState is the internal cancellation boundary for lifecycle
// owners that do not need caller-facing run/lease validation (shutdown, drain,
// lease loss, relay failure, and provisional admission teardown). It marks the
// exact registered runState under persistMu before signalling either the run or
// its admission context. expected, when non-nil, prevents a stale relay from
// cancelling a successor. admissionOnly limits Drain's early gate to provisional
// entries; active runs are left for GracefulDrain/Close.
func (s *Service) cancelRegisteredRunState(id session.SessionID, st *runState, expected *agent.Run, admissionOnly bool) {
	if st == nil {
		if expected != nil {
			expected.Cancel()
		}
		return
	}
	st.persistMu.Lock()
	s.mu.Lock()
	current := s.runs[id] == st
	run, admissionCancel := st.run, st.admissionCancel
	if !current || (expected != nil && run != expected) || (admissionOnly && run != nil) {
		s.mu.Unlock()
		st.persistMu.Unlock()
		if expected != nil && (!current || run != expected) {
			expected.Cancel()
		}
		return
	}
	st.cancelSignaled = true
	s.mu.Unlock()
	st.persistMu.Unlock()
	if admissionCancel != nil {
		admissionCancel()
	}
	if run != nil {
		run.Cancel()
	}
}

func (s *Service) cancelRegisteredRun(id session.SessionID, run *agent.Run) {
	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	s.cancelRegisteredRunState(id, st, run, false)
}

// CancelChild cancels ONE child (a subagent) of the session's in-flight run,
// addressed by its child session id (the `agentId:` trailer / subagent.start
// child_id). It mirrors Approve exactly: LookupRun, then the store fallback —
// ErrNotFound for an unknown session, ErrNoActiveRun for a known-but-runless
// one. A live run that does not hold the child (unknown id, or the child
// already finished) yields ErrChildNotFound (HTTP 404; the stream-frame path
// ignores that race by design instead).
func (s *Service) CancelChild(ctx context.Context, id session.SessionID, childID string) error {
	// The parent session owns the live child registry; reject a foreign caller
	// before probing it or sending a child cancellation.
	if _, err := s.GetSession(ctx, id); err != nil {
		return err
	}
	run, ok := s.LookupRun(id)
	if ok {
		if !run.CancelChild(childID) {
			return ErrChildNotFound
		}
		return nil
	}
	return s.noActiveRun(ctx, id)
}

// noActiveRun distinguishes "unknown session" (ErrNotFound) from "known session,
// no in-flight run" (ErrNoActiveRun) by loading from the store.
func (s *Service) noActiveRun(ctx context.Context, id session.SessionID) error {
	if _, err := s.GetSession(ctx, id); err != nil {
		return err
	}
	return ErrNoActiveRun
}

// Persist saves the current state of the session backing id, if a run is
// registered for it. It is the seam the adapters call when a run enters the
// awaiting state (so a persisted awaiting session is loadable for re-attach
// after a restart) and at run end (so the terminal state is durable). The engine
// mutates the session in place, so this captures whatever state it is in now. A
// best-effort no-op when no run is registered.
//
// When the session is StateAwaiting, Persist also marks the runState.awaiting
// flag. Close uses that signal to protect the durable awaiting snapshot before
// cancelling the local run in memory, preventing the terminal relay from
// overwriting the awaiting resume point with cancelled. Persist is
// called by the relay/test AFTER
// observing an event (EvPermissionAsk → loop parked, or EvResult → loop done), so
// reading sess.State here races no concurrent loop write (the loop is parked or
// exited; the state write happened-before the event the caller observed). The
// flag is a server-layer atomic, never read by the engine loop.
func (s *Service) Persist(ctx context.Context, id session.SessionID) {
	// A relay persists a run on behalf of its request caller. Authorize before
	// consulting the live registry so a foreign persist is a true no-op.
	if _, err := s.GetSession(ctx, id); err != nil {
		return
	}
	s.mu.Lock()
	st, ok := s.runs[id]
	s.mu.Unlock()
	if !ok {
		return
	}
	// Serialize the durable-awaiting admission and marker resolution with drain's
	// lifecycle snapshot. Drain either sees the successful awaiting marker or
	// waits for a failed save and treats the run as non-awaiting.
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	current := s.runs[id] == st
	s.mu.Unlock()
	if !current || st.preserveDurable.Load() {
		return
	}
	if !s.mutationLeaseHeld(id) {
		return
	}
	s.persistRun(ctx, id, st)
	if st.awaiting.Load() {
		if ask, pending := st.sess.PendingAsk(); pending {
			st.awaitingAskID = ask.AskID
		}
	}
}

// persistPermissionAsk is Persist with control-event correlation. A detached
// relay can observe permission.ask after an approval/cancellation already won;
// in that ordering the aggregate is resuming and must not be read or persisted.
func (s *Service) persistPermissionAsk(ctx context.Context, id session.SessionID, askID string) {
	if _, err := s.GetSession(ctx, id); err != nil {
		return
	}
	s.mu.Lock()
	st, ok := s.runs[id]
	s.mu.Unlock()
	if !ok {
		return
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	current := s.runs[id] == st
	s.mu.Unlock()
	if !current || st.preserveDurable.Load() || st.cancelSignaled {
		return
	}
	if st.resolvedAskID == askID && askID != "" {
		return
	}
	// A different ask proves any prior resolution marker is obsolete.
	st.resolvedAskID = ""
	if !s.mutationLeaseHeld(id) {
		return
	}
	s.persistRun(ctx, id, st)
	if st.awaiting.Load() {
		st.awaitingAskID = askID
	}
}

func (s *Service) persistRun(ctx context.Context, id session.SessionID, st *runState) {
	// Save FIRST, then mark awaiting on success (H1 ordering): the flag must be
	// set only after the durable StateAwaiting snapshot has actually landed, so
	// Close protects only a real resumable handoff. Set-before-save would let
	// Close suppress the terminal save even though no resume point exists.
	err := s.saveSession(ctx, st.sess)
	if err != nil {
		// Persistence is best-effort: a Save failure must not break the live
		// stream. The run continues from in-memory state; only resume-across-
		// restart is affected. Leave the awaiting flag unset so Close does not
		// preserve a snapshot that never landed.
		_ = err
		return
	}
	if st.sess.State == session.StateAwaiting {
		st.awaiting.Store(true)
		// The parked aggregate may be reloaded for approval before FinishRun.
		s.mu.Lock()
		if s.runs[id] == st {
			s.publishLiveInstructionsLocked(st.sess)
		}
		s.mu.Unlock()
	}
	if st.sess.TitleRevision != st.titleRevision {
		s.publishTitle(context.WithoutCancel(ctx), st.sess)
		st.titleRevision = st.sess.TitleRevision
	}
	// Title work is submitted only after the completed chat snapshot (including
	// the ingress-captured source) is durable. Submission is non-blocking.
	if st.sess.State == session.StateCompleted && st.sess.TitleGeneration == session.TitleGenerationPending && len(st.sess.TitleSourcePrompts()) > 0 {
		s.submitTitleGeneration(id)
	}
}

// completeRelay persists a terminal run before the relay removes its registry
// entry. It is deliberately internal: authorization occurred at run entry, while
// this late completion must retain dead-client persistence without a request
// principal.
func (s *Service) completeRelay(ctx context.Context, id session.SessionID, run *agent.Run) {
	s.mu.Lock()
	st := s.runs[id]
	matches := st != nil && st.run == run
	s.mu.Unlock()
	if !matches {
		return
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	current := s.runs[id] == st && st.run == run
	s.mu.Unlock()
	// A delayed relay must not inspect or persist a successor's live session.
	if !current || st.preserveDurable.Load() {
		return
	}
	if st.sess.State == session.StateCompleted || st.sess.State == session.StateCancelled || st.sess.State == session.StateFailed {
		s.persistRun(ctx, id, st)
	}
}

// finishRelayRun is the one terminal path for wire relays: persist first so a
// disconnected client cannot lose the terminal snapshot, then release the run.
func (s *Service) finishRelayRun(ctx context.Context, id session.SessionID, run *agent.Run) {
	if s.finishExactPlanRun(ctx, id, run) {
		return
	}
	s.completeRelay(ctx, id, run)
	s.FinishRun(id, run)
}

// admitRunEvent orders the durable projection against shutdown without holding
// persistMu across EventLog I/O. An admitted terminal or matching retraction
// invalidates the old handoff before drain can freeze it, regardless of append
// success. After the freeze, omit only the shutdown-local cancellation records;
// the live wire is unchanged.
func (s *Service) admitRunEvent(id session.SessionID, ev session.Event) bool {
	if ev.RunID == "" {
		return true
	}
	s.mu.Lock()
	st := s.runs[id]
	s.mu.Unlock()
	if st == nil {
		return true
	}
	st.persistMu.Lock()
	defer st.persistMu.Unlock()
	s.mu.Lock()
	current := s.runs[id] == st && st.run != nil && st.run.RunID() == ev.RunID
	s.mu.Unlock()
	if !current {
		return true
	}
	if st.preserveDurable.Load() {
		switch ev.Type {
		case session.EvResult:
			if ev.Result != nil && ev.Result.Stop == session.StopCancelled {
				return false
			}
		case session.EvPermissionRetract:
			if ev.Ask != nil && ev.Ask.AskID == st.preservedAskID {
				return false
			}
		}
	} else {
		switch ev.Type {
		case session.EvResult:
			st.terminalEventAdmitted = true
		case session.EvPermissionRetract:
			if ev.Ask != nil && ev.Ask.AskID != "" && ev.Ask.AskID == st.awaitingAskID {
				st.resolvedAskID = ev.Ask.AskID
			}
		}
	}
	return true
}

// appendEvent durably records one projected relay event to the configured
// EventLog. A nil EventLog is a no-op. The caller owns failure diagnostics so a
// run-scoped recorder can make the warning sticky while continuing later
// attempts.
//
// It is ALSO the SINGLE site that stamps session.Event.Actor: the attribution
// is derive-at-append, read from the CONTEXT PRINCIPAL — the
// verified caller who drove this request — so the loop stays storage- and
// identity-agnostic and every emit site leaves Actor nil. Callers pass a
// cancel-detached ctx (context.WithoutCancel), which preserves the context VALUES
// and therefore the caller. For a live exact verdict, the recorder passes
// that control's context for only its matching EvApproval. A request with no
// verified caller leaves it nil — absence is never fabricated. Do not add a
// second stamping path.
func (s *Service) appendEvent(ctx context.Context, id session.SessionID, ev session.Event) error {
	if s.cfg.EventLog == nil {
		return nil
	}

	if !s.admitRunEvent(id, ev) {
		return nil
	}
	if !s.mutationLeaseHeld(id) {
		return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	// The actor is the verified caller who ACTED, NOT the session's owner. The two
	// are different questions and can be different values: unless
	// Config.OwnershipEnforced is set, ownsResource admits any caller to any
	// session, and an owner-derived stamp would put caller A on every event of a
	// run caller B drove (worst on EvApproval, where the record IS a human
	// granting a tool permission). The owner stays the identity of record for "whose is this?"; the
	// actor answers "who did this?". PrincipalFromContext returns a COPY, so a
	// later mutation cannot rewrite an already-recorded event.
	ev.Actor = session.PrincipalFromContext(ctx)
	// The cursor seam is used when the backend offers it, because THIS
	// is where a durable position is assigned. AC7.8 is a structural claim, not a
	// performance one: the position must be minted at the persistence chokepoint
	// and nowhere else — never at an emit site in the loop, which stays
	// storage-agnostic and never imports port.CursorEventLog at all.
	//
	// "Exactly one append per event" means one append per appended RECORD. The
	// RunEventRecorder deliberately COALESCES streaming text deltas into bounded
	// chunks before they reach here, so a turn of N delta events legitimately
	// becomes one record; what must never happen is the same record being appended
	// twice, or a second write path minting a rival position.
	//
	// The returned cursor is deliberately DISCARDED. Readers get their positions
	// from the log itself via ReadAfter, which is exactly what lets a watcher in
	// another process follow this append; remembering it here would create a second
	// source of truth that only the appending replica could see.
	if log := s.cursorLog; log != nil {
		if _, err := log.AppendEvent(ctx, id, ev); err != nil {
			s.noteAppendGap(ctx, id, log, err)
			return err
		}
		return nil
	}
	return s.cfg.EventLog.Append(ctx, id, ev)
}

// relayEvent applies the SHARED per-event relay discipline (durable event-log
// recording plus the plan-mode auto-approve observer, issue #206) that every
// event-relay loop (gRPC Converse, gRPC ApprovePlan, HTTP relayRunSSE, HTTP
// relayEventsSSE) must run for EACH observed event, BEFORE the call site's own
// wire write. It returns forward=true when the event should be sent on the
// client wire, forward=false when it is log-only (consumed by the durable log
// ONLY, NOT relayed to the client). It performs, in order:
//
//  1. Observe the event through the run-scoped durable recorder. It buffers
//     streaming deltas and durably flushes them before this event when it is a
//     boundary; client liveness never gates observation, so the post-disconnect
//     tail still includes the terminal EvResult. A nil recorder skips this step
//     for a stream its producer has recorded already (ApprovePlan).
//  2. skip the client wire for the five log-only kinds (EvApproval,
//     EvCompactionArchive, EvUserPrompt, EvNetworkAttempt, EvRequestManifest)
//     — recorded above but NOT forwarded. EvAuthorizationRequired and
//     EvAuthorizationResolved ARE forwarded.
//  3. on EvPermissionAsk: Persist (snapshot semantics, gated to the healthy
//     path — the passed ctx, NOT the cancel-detached one) and — when autoApprove
//     is true — MaybeAutoApprovePlan (the headless auto-approve observer).
//
// The autoApprove flag gates whether MaybeAutoApprovePlan fires: the live
// Converse/relayRunSSE paths pass true (they observe a fresh parked plan ask);
// the ApprovePlan/relayEventsSSE paths pass false (they are ALREADY resolving a
// plan ask — running auto-approve inside the ApprovePlan stream would recurse).
// Each call site retains its OWN wire framing (gRPC Send vs SSE Write), its
// cancel-on-error, and its drain-to-discard guard.
func (s *Service) relayEvent(ctx context.Context, id session.SessionID, ev session.Event, autoApprove bool, recorder *RunEventRecorder) (forward bool) {
	if recorder != nil {
		recorder.Observe(ev)
	}
	// A non-ask event means the run is PROGRESSING (a tool result, a turn end, a
	// verdict, the terminal EvResult) — it is no longer parked awaiting. Clear the
	// runState.awaiting flag so Close's cancel loop does not skip a resumed-mid-
	// stream run (which would leave it StateRunning in the store on shutdown). The
	// flag is (re)set by Persist when EvPermissionAsk parks the run again. Race-free:
	// the atomic is mutated here on the relay thread and only read by Close. EvPermissionAsk
	// itself is handled below (Persist sets the flag), so it is excluded from this clear.
	if ev.Type != session.EvPermissionAsk {
		s.mu.Lock()
		st := s.runs[id]
		s.mu.Unlock()
		if st != nil {
			st.persistMu.Lock()
			st.awaiting.Store(false)
			st.awaitingAskID = ""
			st.persistMu.Unlock()
		}
	}
	// EvApproval (3a), EvCompactionArchive (3b), and EvUserPrompt are
	// consumed by the durable log ONLY — appended above but NOT relayed to the
	// client wire. EvNetworkAttempt and EvRequestManifest are the
	// remaining isPublicEvent exclusions. authorization.required/resolved ARE
	// relayed — cmd/mecatui/client/msgs.go decodes them into MCPAuthorizationMsg,
	// the client's only signal to show the MCP-authorization modal.
	if !isPublicEvent(ev) || ev.Type == session.EvApproval || ev.Type == session.EvCompactionArchive || ev.Type == session.EvUserPrompt {
		return false
	}
	if ev.Type == session.EvPermissionAsk {
		askID := ""
		if ev.Ask != nil {
			askID = ev.Ask.AskID
		}
		s.persistPermissionAsk(ctx, id, askID)
		if autoApprove {
			s.MaybeAutoApprovePlan(ctx, id, ev)
		}
	}
	return true
}

// MaybeAutoApprovePlan fires the plan-mode auto-approve (issue #206) when
// the Service observes a parked plan-approval ask on a headless deployment. It is
// called by the gRPC/HTTP relay loops alongside appendEvent+Persist for every
// EvPermissionAsk, and by tests simulating the relay. It is a NO-OP unless ALL of
// the following hold:
//
//  1. cfg.PlanModeAutoApprove is true (the OPT-IN operator flag — DEFAULT OFF).
//  2. The ask is plan-originated (session.AskOriginPlan — a PresentPlan call).
//  3. The deployment is headless (no interactive human approver — the engine's
//     Deps.Interactive is false). An interactive deployment surfaces the ask to
//     the human instead; auto-approve must NOT pre-empt a human.
//
// When all three hold, an opted-in live run uses exact plan resolution and its
// reserved server continuation. Legacy live and restored runs keep their
// existing auto-approve choreography. The loud diagnostic tells the operator
// that no human reviewed the plan. This never resolves an ordinary ask and does
// not bypass the PresentPlan gate.
func (s *Service) MaybeAutoApprovePlan(ctx context.Context, id session.SessionID, ev session.Event) {
	if !s.cfg.PlanModeAutoApprove || s.cfg.Interactive {
		return
	}
	if ev.Type != session.EvPermissionAsk || ev.Ask == nil {
		return
	}
	if ev.Ask.Origin != session.ApprovalOriginPlan {
		return
	}
	generation := s.captureRunEntryGeneration(id)
	// Emit the LOUD diagnostic BEFORE the verdict: the operator must see that no
	// human reviewed this plan. The note is also the operator-visible reason on
	// the session.
	s.cfg.Diagnostics.Log(ctx, port.LevelWarn,
		"plan_mode_auto_approve: auto-approving plan (NO HUMAN REVIEW)",
		"session", string(id), "ask_id", ev.Ask.AskID, "tool", ev.Ask.Tool)
	// Resolve the parked plan ask. Two cases:
	//
	//  1. LIVE RUN (same-process): the run is registered in s.runs and parked on
	//     the ask. Deliver the verdict directly via run.Approve (the same path the
	//     gRPC ResumeApproval frame takes) — the run terminates StopPlanApproved and
	//     the mode flips at the terminal boundary.
	//  2. CROSS-PROCESS (the run died): no live run; the session is StateAwaiting in
	//     the store. Use the EXISTING ApprovePlan path (resumeFromAwaiting) which
	//     re-enters the loop and drives the continuation atomically.
	//
	// Case 1 is the common headless path (the run is parked in-process); case 2
	// covers a restart where the process that parked the ask died.
	if run, ok := s.LookupRun(id); ok {
		s.mu.Lock()
		st := s.runs[id]
		serverOwned := st != nil && st.run == run && st.serverOwnedPlanContinuation
		s.mu.Unlock()
		if serverOwned {
			// The explicit headless operator setting uses the same exact control
			// as a human verdict on this opted-in run. Its terminal relay owns the
			// one proceed run; do not launch the legacy observer's copy.
			if _, err := s.ResolvePlanAsk(ctx, id, run.RunID(), ev.Ask.AskID, session.VerdictAllowOnce); err != nil {
				s.cfg.Diagnostics.Log(ctx, port.LevelWarn,
					"plan_mode_auto_approve: auto-approve failed (ask stays parked)",
					"session", string(id))
			}
			return
		}
		// Live run: deliver the verdict through the Service-owned lifecycle gate.
		// Clear may have marked this exact run cancelling after LookupRun; in that
		// case refuse both the verdict and its continuation.
		// Hold the lease before the verdict, so the release the run's settle asks
		// for waits for the proceed run that autoApproveContinuation starts.
		hold := s.holdLease(id)
		if err := s.approveLiveRun(id, run, ev.Ask.AskID, session.VerdictAllowOnce, ""); err != nil {
			hold.end()
			s.cfg.Diagnostics.Log(ctx, port.LevelWarn,
				"plan_mode_auto_approve: auto-approve failed (ask stays parked)",
				"session", string(id), "err", err.Error())
			return
		}
		// The mode flips at the terminal boundary. A continuation run MUST then proceed — a headless auto-approve
		// has no operator to re-prompt, so leaving the session idle (completed at
		// StopPlanApproved) is useless. This mirrors the cross-process path
		// (ApprovePlan's atomic continuation) so BOTH live and cross-process
		// auto-approve end with an execution run, not a parked-completed session.
		// It stays composition-side: the loop only terminates StopPlanApproved +
		// flips the mode; THIS goroutine drives the continuation via the SAME
		// StartRunContent path ApprovePlan uses (loadAndReopen → execute model)
		// carrying agent.PlanApprovedProceedText.
		// Drive the continuation run in the background. The relay that owns the
		// ORIGINAL run's client stream drains the StopPlanApproved terminal; this
		// goroutine waits for the session to reach a terminal state (the verdict
		// terminated the live run) then starts the continuation, draining ITS
		// events to the durable log (appendEvent) so it never wedges. The
		// continuation's events are NOT relayed to the original client stream
		// (same discipline as the cross-process path's drain goroutine).
		go s.autoApproveContinuation(ctx, id, generation, hold)
		return
	}
	// Cross-process: the run is dead, the session is parked in the store. Drive
	// the EXISTING ApprovePlan path (resumeFromAwaiting → continuation run).
	events, err := s.approvePlan(ctx, id, session.ModeDefault, "auto-approved: no human reviewed this plan", generation)
	if err != nil {
		// Fail-safe: log and return. The ask stays parked; the run continues in
		// plan mode (the model iterates). An error here means the session state
		// raced (e.g. a concurrent cancel) — not a safety issue.
		s.cfg.Diagnostics.Log(ctx, port.LevelWarn,
			"plan_mode_auto_approve: auto-approve failed (ask stays parked)",
			"session", string(id), "err", err.Error())
		return
	}
	// Drain the merged event stream in a background goroutine so the relay loop
	// is not blocked. approvePlan has already appended the auto-approved run's
	// events to the durable log; the stream is drained to completion. The relay
	// that owns the client stream handles the client-wire discipline for the
	// ORIGINAL run; this goroutine only ensures the auto-approve continuation is
	// not orphaned.
	go func() {
		for range events {
			// Drain to completion — the continuation run's events are not relayed
			// to a client here (the client's stream is the original run's), but
			// the run must not wedge behind a full channel.
		}
	}()
}

// autoApproveContinuation is the LIVE-path continuation half of
// MaybeAutoApprovePlan (issue #206). After the live run's verdict
// terminates it with StopPlanApproved + the mode flip, a headless auto-approve
// has no operator to re-prompt — so this drives the continuation execution run
// (the SAME atomic behavior as ApprovePlan's cross-process continuation): it
// waits for the session to reach a terminal state (the verdict terminated the
// live run), then starts a fresh run via StartRunContent carrying
// agent.PlanApprovedProceedText, and drains that run's events to the durable
// log (appendEvent) so it never wedges. The continuation's events are NOT
// relayed to the original client stream (the relay that owns the original run's
// stream handles client-wire discipline; this goroutine only ensures the
// continuation is not orphaned, mirroring the cross-process drain goroutine).
//
// It is bounded: a session that never reaches a terminal state (e.g. a
// concurrent cancel/error) gives up after autoApproveWaitTimeout and logs a
// WARN — fail-safe, never a wedge. A session that terminated with anything other
// than StopPlanApproved (cancel/error) is NOT continued (the plan was not
// approved); only a StopPlanApproved terminal proceeds, matching
// ApprovePlan's `resumedStop == StopPlanApproved` gate.
func (s *Service) autoApproveContinuation(ctx context.Context, id session.SessionID, generation runEntryGeneration, hold *leaseHold) {
	// The continuation acts without a user request, so it has no access token.
	logCtx := detachFromRequest(context.WithoutCancel(ctx))
	deadline := time.Now().Add(autoApproveWaitTimeout)
	// MaybeAutoApprovePlan took this hold before the verdict. Every path that
	// starts no proceed run ends it here, which runs the release the plan run's
	// settle asked for meanwhile; a plan run that has not settled yet releases
	// when it does.
	defer hold.end()
	for {
		sess, err := s.GetSession(logCtx, id)
		if err != nil {
			// Session gone — nothing to continue. Fail safe.
			return
		}
		if sess.State == session.StateCompleted || sess.State == session.StateCancelled || sess.State == session.StateFailed {
			// Only proceed to a continuation when the run terminated at
			// StopPlanApproved (the plan-approval clean terminal that flipped
			// the mode). Any other terminal (cancel/error) means the plan was
			// NOT approved — do NOT start a continuation run.
			if reason, ok := sess.RecordedStopReason(); !ok || reason != session.StopPlanApproved {
				return
			}
			break
		}
		if time.Now().After(deadline) {
			s.cfg.Diagnostics.Log(logCtx, port.LevelWarn,
				"plan_mode_auto_approve: continuation not started (session did not reach a terminal state in time)",
				"session", string(id))
			return
		}
		time.Sleep(autoApprovePollInterval)
	}
	// Start the continuation run via the SAME path StartRunContent uses
	// (loadAndReopen → engineAndEnvironmentFor CASE 1 rebuild on the flipped
	// mode → execute model). The StopPlanApproved-completed session is reopened
	// to idle by loadAndReopen.
	proceed := agent.PlanApprovedProceedText + "\n\nOperator note: auto-approved: no human reviewed this plan"
	if hook := s.beforeAutoApproveContinuationStart; hook != nil {
		hook()
	}
	cont, cerr := s.startRunContent(logCtx, id, proceed, nil, runPurposeChat, generation, false, false)
	if cerr != nil {
		s.cfg.Diagnostics.Log(logCtx, port.LevelWarn,
			"plan_mode_auto_approve: continuation run failed to start",
			"session", string(id), "err", cerr.Error())
		// The plan run's relay may not have called FinishRun yet, so no release
		// may be pending on the hold, and a late FinishRun can find its run no
		// longer registered and release nothing. End the hold and ask for the
		// release here; it is a no-op while a run is still registered.
		hold.end()
		s.releaseLeaseIfSettled(id)
		return
	}
	// The proceed run is registered and keeps the lease itself; its settle
	// releases it.
	hold.end()
	recorder := NewRunEventRecorder(logCtx, s, id)
	for ev := range cont.Events() {
		recorder.Observe(ev)
	}
	recorder.Close()
	s.FinishRun(id, cont)
}

// autoApproveWaitTimeout bounds how long autoApproveContinuation waits for the
// live run to reach a terminal state before giving up (fail-safe, never a
// wedge). Generous: a plan-approval run terminates promptly after the verdict,
// but a slow provider/tool turn must not be cut short.
const autoApproveWaitTimeout = 30 * time.Second

// autoApprovePollInterval is the GetSession poll cadence while waiting for the
// live run to terminate. Short so the continuation starts promptly after the
// verdict terminates the run.
const autoApprovePollInterval = 10 * time.Millisecond

// acquireMutationLease acquires a lease for one serialized management mutation
// and returns its cleanup. A lease already held for the session lifetime is left
// untouched; a lease newly acquired by this mutation is released on every exit.
// The caller must hold runEntryMu for id.
func (s *Service) acquireMutationLease(ctx context.Context, id session.SessionID) (func(), error) {
	return s.acquireScopedLease(id, func() error { return s.acquireLease(ctx, id) })
}

// acquireScopedLease runs acquire and returns a cleanup that releases the lease
// only when this call newly installed it; a lease already held for the session
// lifetime is left untouched. The caller must hold runEntryMu for id.
func (s *Service) acquireScopedLease(id session.SessionID, acquire func() error) (func(), error) {
	s.mu.Lock()
	_, preHeld := s.heldLeases[id]
	s.mu.Unlock()
	if err := acquire(); err != nil {
		return func() {}, err
	}
	s.mu.Lock()
	_, held := s.heldLeases[id]
	s.mu.Unlock()
	if preHeld || !held {
		return func() {}, nil
	}
	return func() { s.releaseLease(id) }, nil
}

// acquireMutationLeaseForStaleSettle is acquireMutationLease's counterpart for
// SettleIfStale ONLY (the composition-level stale-session reconcile sweep,
// issue #475). Every OTHER caller of acquireLease/acquireMutationLease
// deliberately fails fast forever once lostOwnership[id] is set — once this
// process has been told it lost a session's lease, it must never quietly
// resume acting as owner without an explicit CloseSession, even if the
// backend would technically permit a fresh Acquire
// (TestAwaitingLeaseLossRetractsLocalAskPreservesSnapshot and the Scenario5/7
// session-affinity-and-handoff tests pin this: a stale owner must stay
// refused even when no successor ever actually took the lease over).
//
// SettleIfStale is different: its caller is authorized as the system
// stale-reconciler (staleReconcileAuthorized, serverkit/server/
// stale_maintenance.go), reachable only from the composition-level sweep
// goroutine (internal/app/session_reconcile.go) — never from a gRPC/HTTP
// request, since admissiblePrincipal (authn.go) rejects any externally
// authenticated principal carrying the internal issuer or the system grant
// type (pinned by TestCallerIdentityEdgeRejectsMalformedPrincipal's "system
// grant"/"internal issuer sys" cases). That caller has already independently
// verified, via SessionStale's age-horizon-first test plus a local IsLive
// check, that id is a genuine crash orphan — never a live handoff in
// progress. For exactly that narrow, pre-verified case a real re-Acquire is
// safe: flocklease.Renew's ErrLeaseHeld does not distinguish "a real
// competitor took it" from "this record simply expired because a renew
// landed late" (a missed tick, GC pause, backend blip), so once real time has
// passed the record may simply be free again — and that is the only way a
// session recovered by the sweep (never closed, so closeSessionLocal's
// tombstone-clear is never reached) becomes re-acquirable short of a process
// restart. A genuine live successor still correctly refuses this via
// ErrLeaseHeld below, so this narrows the fail-fast; it does not weaken the
// exclusion. It deliberately skips acquireLease's drain gate (unlike every
// other caller): repairing an already-crash-orphaned session is cleanup, not
// a new admission, so a shutting-down replica settling one before it exits is
// safe and desirable, not something Drain() needs to steer away from.
func (s *Service) acquireMutationLeaseForStaleSettle(ctx context.Context, id session.SessionID) (func(), error) {
	return s.acquireScopedLease(id, func() error { return s.acquireLeaseCore(ctx, id, true) })
}

func (s *Service) mutationLeaseHeld(id session.SessionID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.SessionLease == nil || s.leaseDisabled {
		return true
	}
	h := s.heldLeases[id]
	return h != nil && h.valid && h.ctx.Err() == nil
}

func (s *Service) mutationLeaseContext(parent context.Context, id session.SessionID) (context.Context, func(), func() bool) {
	s.mu.Lock()
	h := s.heldLeases[id]
	leasingRequired := s.cfg.SessionLease != nil && !s.leaseDisabled
	s.mu.Unlock()
	if !leasingRequired {
		return parent, func() {}, func() bool { return true }
	}
	if h == nil {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx, func() {}, func() bool { return false }
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(h.ctx, cancel)
	cleanup := func() {
		stop()
		cancel()
	}
	stillHeld := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.heldLeases[id] == h && h.valid && h.ctx.Err() == nil
	}
	return ctx, cleanup, stillHeld
}

// acquireLease takes (or confirms) the cross-process single-writer lease for id.
// It is called at the run-entry seam AFTER the
// per-session runEntryMu so same-process exclusion stays cheap and the
// resumeMu->runEntryMu lock order holds; the lease is the CROSS-process layer on
// top of that in-process lock.
//
// It is nil-safe (no SessionLease wired -> nil, the byte-identical default) and
// session-scoped: the lease is acquired ONCE, on first run-entry, and held for
// the session's life (a re-entry while already held is a no-op). On a competing
// live owner it returns ErrSessionLeasedElsewhere; on ErrLeaseUnsupported it
// stickily disables leasing (one INFO) and returns nil. Any other Acquire error
// is surfaced as an infrastructure failure (the operator misconfigured the
// backend; fail loud rather than silently run two writers).
//
// HOLD-FOR-SESSION-LIFE is the default and is deliberate: once Acquire succeeds
// the lease is kept even if the caller's subsequent run-launch
// (engineAndEnvironmentFor) fails — it is released by CloseSession / shutdown
// (releaseLease), and a failed admission leaves it held. The one exception is a
// prompt refused because the session awaits an approval: it gives back a lease
// it took, so that any replica can resolve the approval.
// Config.LeaseReleaseWhenIdle adds one more release point:
// releaseLeaseIfSettled, called once a run has settled (terminal snapshot saved,
// run out of the registry) or a control started none. A lease hold (holdLease)
// defers it across the two runs of an accepted plan approval, so the lease a
// continuation re-enters through here is still the one the plan run held.
// Without the option a release per run would drop the lease between turns and let
// a competitor steal a session this process is still driving across re-entries,
// so do not add a run-scoped release anywhere else.
//
// The Acquire RPC is bounded by leaseAcquireTimeout so a wedged backend cannot
// stall run-entry indefinitely (this runs under s.runEntryMu on the hot path).
func (s *Service) acquireLease(ctx context.Context, id session.SessionID) error {
	// Drain gate (mecak8s): once Drain is armed, refuse new run-entries
	// BEFORE leasing/launching so a shutting-down replica steers new traffic to a
	// survivor. Checked here (the single run-entry chokepoint covering
	// StartRunContent + resumeFromAwaiting) so both prompt and awaiting-resume
	// paths are gated uniformly. Live approval/control paths perform their own
	// drain and exact-held-capability checks because they do not reacquire here.
	if s.draining.Load() {
		return fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	return s.reaffirmLease(ctx, id)
}

// reaffirmLease is acquireLease's body MINUS the new-run-entry drain gate. It
// exists for close/shutdown authorization settlement (prepareAuthorizationClose),
// which reaffirms a lease this process may already hold for ids discovered from
// its OWN bookkeeping (heldLeases/brokerAttachments/authorizationExpiry) — never
// a fresh admission — so the drain gate (which exists to refuse NEW run-entries)
// must not reject it: Close() legitimately runs after Drain() has armed.
func (s *Service) reaffirmLease(ctx context.Context, id session.SessionID) error {
	return s.acquireLeaseCore(ctx, id, false)
}

// acquireLeaseCore is the Acquire -> classify -> install-and-renew sequence
// shared by reaffirmLease (bypassTombstone=false: every normal caller —
// run-entry, ApproveRun's awaiting-resume, RenameSession/DeleteSession/other
// management mutations) and acquireMutationLeaseForStaleSettle
// (bypassTombstone=true: SettleIfStale ONLY). bypassTombstone is the ONE
// safety-relevant axis the two policies differ on — whether a prior
// definitive-loss tombstone (lostOwnership[id], set by onLeaseLost) hard-refuses
// before ever attempting a real Acquire, or is treated as stale evidence that
// deserves a genuine re-Acquire attempt. See reaffirmLease's and
// acquireMutationLeaseForStaleSettle's doc comments for why each policy is
// correct for its callers; do not change this parameter's meaning without
// re-reading both.
func (s *Service) acquireLeaseCore(ctx context.Context, id session.SessionID, bypassTombstone bool) error {
	if s.cfg.SessionLease == nil {
		return nil
	}
	s.mu.Lock()
	if s.leaseDisabled {
		s.mu.Unlock()
		return nil
	}
	if _, lost := s.lostOwnership[id]; lost && !bypassTombstone {
		s.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	}
	if h, held := s.heldLeases[id]; held {
		valid := h.valid
		s.mu.Unlock()
		if valid {
			return nil // already ours for this session; acquire only on first entry.
		}
		if !bypassTombstone {
			return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
		}
		// bypassTombstone: an invalid held entry here is stale local bookkeeping
		// deliberately left behind by onLeaseLost's preserveAwaiting branch
		// (heldLeases[id] is NOT deleted there, only marked invalid). Fall through
		// to a real Acquire instead of permanently refusing — the post-Acquire
		// install below replaces it rather than mistaking it for a live winner.
	} else {
		s.mu.Unlock()
	}

	acqCtx, acqCancel := context.WithTimeout(ctx, leaseAcquireTimeout)
	lease, err := s.cfg.SessionLease.Acquire(acqCtx, id, s.cfg.LeaseOwner)
	acqCancel()
	switch {
	case errors.Is(err, port.ErrLeaseHeld):
		return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, id)
	case errors.Is(err, port.ErrLeaseUnsupported):
		s.mu.Lock()
		firstTime := !s.leaseDisabled
		s.leaseDisabled = true
		s.mu.Unlock()
		s.cfg.MutationCapability.Disable()
		if firstTime {
			s.cfg.Diagnostics.Log(ctx, port.LevelInfo, "session leasing unsupported by backend; disabling (running without cross-process exclusion)",
				"owner", s.cfg.LeaseOwner)
		}
		return nil
	case err != nil:
		return fmt.Errorf("server: acquire session lease %q: %w", id, err)
	}

	// Store the hold and start the renewer. A second acquire that raced us (lost
	// the Acquire call, won the map insert) is collapsed: keep the first, cancel
	// our just-started renewer for the duplicate. The dup check only collapses
	// against a VALID existing entry — a stale invalid one (the
	// bypassTombstone fall-through case above) must not be mistaken for a live
	// winner, or the freshly Acquired lease would be silently dropped without
	// ever being released.
	renewCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.mu.Lock()
	if bypassTombstone {
		// The backend just proved id is free/ours again — any earlier
		// definitive-loss tombstone no longer applies to this now-verified-orphaned
		// session.
		delete(s.lostOwnership, id)
	}
	if existing, dup := s.heldLeases[id]; dup && existing.valid {
		s.mu.Unlock()
		cancel()
		return nil
	}
	h := &heldLease{lease: lease, ctx: renewCtx, cancel: cancel, valid: true}
	s.cfg.MutationCapability.Grant(id)
	s.heldLeases[id] = h
	s.mu.Unlock()
	go s.renewLoop(renewCtx, id, h)
	return nil
}

// renewLoop refreshes the held lease for id on a ticker until renewCtx is
// cancelled (CloseSession / shutdown). The renewer is OWNED BY Service -- the
// loop never imports port.SessionLease (the storage-agnostic discipline).
//
// GENERATION IDENTITY: the heldLease pointer captured at startup identifies this
// renewer generation. Every completion rechecks that heldLeases[id] is still that
// exact pointer before updating state or declaring loss, so a delayed backend call
// can never affect a CloseSession/reacquire successor.
//
// LOSS HANDLING is graceful for TRANSIENT faults, definitive for ErrLeaseHeld:
//   - Renew -> ErrLeaseHeld is DEFINITIVE loss (someone else took the lease): cancel
//     the run immediately.
//   - Any other (transient/infra) Renew error gets a GRACE: with TTL/3 ticks there
//     are ~3 attempts before real expiry, so a single backend blip must not kill a
//     long reasoning turn. We declare loss only once a renew has failed AND
//     clock.Now() is within one renew-interval of the lease's Expiry (i.e. the next
//     tick would land past expiry). Until then we keep the run and retry next tick.
//   - A ctx-cancelled error is just shutdown/close racing a tick -> exit quietly.
func (s *Service) renewLoop(renewCtx context.Context, id session.SessionID, expected *heldLease) {
	ticker := time.NewTicker(s.cfg.LeaseRenewInterval)
	defer ticker.Stop()
	renewTimeout := s.cfg.LeaseRenewInterval / leaseRenewFraction
	if renewTimeout <= 0 {
		renewTimeout = s.cfg.LeaseRenewInterval
	}
	for {
		select {
		case <-renewCtx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			if s.heldLeases[id] != expected {
				s.mu.Unlock()
				return
			}
			lease := expected.lease
			s.mu.Unlock()

			rCtx, rCancel := context.WithTimeout(renewCtx, renewTimeout)
			refreshed, err := s.cfg.SessionLease.Renew(rCtx, lease)
			rCancel()

			// Renew implementations may complete after cancellation. In all cases the
			// captured pointer, not merely the session id, is the generation fence.
			s.mu.Lock()
			current := s.heldLeases[id] == expected
			if current && err == nil {
				expected.lease = refreshed
			}
			s.mu.Unlock()
			if !current {
				return
			}

			switch {
			case errors.Is(err, context.Canceled):
				return // shutdown / close raced the tick.
			case errors.Is(err, port.ErrLeaseHeld):
				// Definitive loss: a competitor holds it now.
				s.onLeaseLost(renewCtx, id, expected, err)
				return
			case err != nil:
				// Transient/infra fault: keep the run unless we are within one renew
				// interval of expiry (the next tick would land past it).
				if s.cfg.Now().Add(s.cfg.LeaseRenewInterval).Before(lease.Expiry) {
					continue // still have headroom; retry next tick.
				}
				s.onLeaseLost(renewCtx, id, expected, err)
				return
			}
		}
	}
}

// onLeaseLost handles a declared lease loss only when expected remains the
// current hold. Local mutation capability is invalidated before any live run is
// stopped. For a durably parked awaiting run, its exact local ask is withdrawn
// and the run remains parked at its durable authorization handoff point. The
// lifecycle record remains until its relay drains and FinishRun performs
// identity-safe removal. A lightweight lost-owner tombstone prevents this stale
// Service from reacquiring the session.
// The successor now owns durable state, so any process-local authorization expiry
// timer and local broker transaction are also stopped/invalidated here; the
// durable snapshot itself is never mutated. Do not acquire runEntryMu here: lease
// loss cancels operations that may be holding it, so waiting for that lock would
// deadlock their cancellation. leaseLossMu IS taken, for the whole body, to keep
// the tombstone-set + Release sequence atomic against ReconcileLeaseLossTombstone's
// trial Acquire for the same id (see leaseLossMu's own doc comment).
func (s *Service) onLeaseLost(ctx context.Context, id session.SessionID, expected *heldLease, cause error) {
	unlock := s.leaseLossMu.lock(id)
	defer unlock()

	s.stopAuthorizationExpiry(id)
	s.invalidateLocalAuthorization(context.WithoutCancel(ctx), id)
	var st *runState
	var run *agent.Run
	var leaseCancel context.CancelFunc
	var lease port.Lease
	var askID string
	var preserveAwaiting bool
	s.mu.Lock()
	if s.heldLeases[id] != expected || !expected.valid {
		s.mu.Unlock()
		return
	}
	if current := s.runs[id]; current != nil {
		st = current
		run = current.run
		preserveAwaiting = st.awaiting.Load()
		if preserveAwaiting {
			if ask, pending := st.sess.PendingAsk(); pending {
				askID = ask.AskID
			}
		}
	}
	// Local mutation capability is invalidated before the owning run is stopped.
	expected.valid = false
	s.lostOwnership[id] = struct{}{}
	delete(s.instructionSnapshots, id)
	// Another process now runs this session's agent; run entry registers
	// again if this process wins it back.
	s.cfg.IdentityAgents.Drop(string(id))
	s.cfg.MutationCapability.Invalidate(id)
	leaseCancel = expected.cancel
	lease = expected.lease
	if !preserveAwaiting {
		delete(s.heldLeases, id)
	}
	s.mu.Unlock()
	if run != nil && askID != "" {
		run.RetractPermissionAsk(askID)
	}
	if leaseCancel != nil {
		leaseCancel()
	}
	// A parked authorization remains the durable handoff point: Cancel is
	// intentionally a no-op for its completed run. The service still marks its
	// local run state cancelled to reject stale controls and relay saves.
	s.cancelRegisteredRunState(id, st, nil, false)
	if !preserveAwaiting {
		releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), leaseAcquireTimeout)
		defer releaseCancel()
		if err := s.cfg.SessionLease.Release(releaseCtx, lease); err != nil {
			s.cfg.Diagnostics.Log(releaseCtx, port.LevelWarn, "session lease release failed after loss",
				"session", string(id), "owner", s.cfg.LeaseOwner, "err", err.Error())
		}
	}
	// Emit diagnostics only after cancellation has been signalled, so observers
	// never see a loss report while the stale lifecycle is still admissible.
	s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "lost session lease; cancelling run",
		"session", string(id), "owner", s.cfg.LeaseOwner, "err", cause.Error())
}

// releaseLease stops the session's renewer and releases its cross-process lease,
// best-effort. It is called by CloseSession and shutdown. The lease VALUE is
// snapshotted UNDER s.mu (port.Lease is an immutable value, so the copy is
// race-free against a concurrent renewer writing heldLeases[id].lease). The
// Release runs on a cancel-detached, short-timeout context (the appendEvent
// precedent) so a shutdown-cancelled ctx cannot abort the release. A nil
// SessionLease or an unheld id is a no-op.
func (s *Service) releaseLease(id session.SessionID) {
	if s.cfg.SessionLease == nil {
		return
	}
	s.mu.Lock()
	h, ok := s.heldLeases[id]
	var lease port.Lease
	valid := false
	removeOnReturn := false
	if ok {
		lease = h.lease // guarded snapshot of the latest token/expiry.
		valid = h.valid
		h.valid = false
		s.cfg.MutationCapability.Invalidate(id)
		delete(s.heldLeases, id)
		if st := s.runs[id]; st != nil {
			st.removeCapabilityOnSettle = valid
		} else {
			removeOnReturn = valid
		}
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	h.cancel() // stop the renewer first.
	if !valid {
		return // declared loss: TTL/takeover owns transition; never release stale ownership.
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), leaseAcquireTimeout)
	defer cancel()
	if err := s.cfg.SessionLease.Release(ctx, lease); err != nil {
		s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "session lease release failed",
			"session", string(id), "owner", s.cfg.LeaseOwner, "err", err.Error())
	}
	if removeOnReturn {
		// No stale run reference remains, so normal teardown can forget the
		// invalidation rather than accumulating a per-session tombstone.
		s.cfg.MutationCapability.Remove(id)
	}
}

// releaseLeaseIfSettled is the Config.LeaseReleaseWhenIdle policy: it gives up
// the session lease once nothing on this process needs it. A run's caller calls
// it after the run's terminal snapshot is saved and the run has left the
// registry (removeRunState), in that order, so a replica never releases a lease
// for a snapshot it has not written. It is not part of removeRunState on
// purpose: removeRunState also runs between the two runs of an accepted plan
// approval, where a release would let another replica win the lease before the
// continuation re-enters.
//
// It takes the session's run-entry lock so that it cannot interleave with a new
// run of the same session that has passed acquireLease but has not registered
// yet. Callers that already hold the lock use releaseLeaseIfSettledLocked.
func (s *Service) releaseLeaseIfSettled(id session.SessionID) {
	if !s.cfg.LeaseReleaseWhenIdle || s.cfg.SessionLease == nil {
		return
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	s.releaseLeaseIfSettledLocked(id)
}

// releaseLeaseIfSettledLocked is releaseLeaseIfSettled for a caller holding
// runEntryMu for id. It shares releaseLease's release path. It keeps the lease
// while the session has a registered run, a run parked for external
// authorization (its expiry timer needs the session to stay this process's), or
// a lease hold. A release asked for while a hold is taken runs when the last
// hold ends.
func (s *Service) releaseLeaseIfSettledLocked(id session.SessionID) {
	if !s.cfg.LeaseReleaseWhenIdle || s.cfg.SessionLease == nil {
		return
	}
	s.mu.Lock()
	if holds := s.leaseHolds[id]; holds != nil {
		holds.releaseWanted = true
		s.mu.Unlock()
		return
	}
	_, live := s.runs[id]
	_, parked := s.authorizationExpiry[id]
	s.mu.Unlock()
	if live || parked {
		return
	}
	s.releaseLease(id)
}

// leaseHoldCount is one session's entry in Service.leaseHolds.
type leaseHoldCount struct {
	holds int
	// releaseWanted records a release that was asked for while a hold was taken.
	releaseWanted bool
}

// leaseHold keeps the session lease on this process while its caller needs it
// with no run of its own registered: between the two runs of a plan approval,
// while a parked run waits for its authorization expiry timer, while an exact
// plan continuation waits for its executor, and while a relay appends a
// control's status. A hold never releases the lease by itself; it defers a
// release that another caller asks for until the last hold ends. A nil hold
// (Config.LeaseReleaseWhenIdle off) does nothing.
type leaseHold struct {
	s     *Service
	id    session.SessionID
	ended atomic.Bool
}

// holdLease takes a lease hold for id. The caller ends it exactly once, with end
// or endLocked; ending it again does nothing.
func (s *Service) holdLease(id session.SessionID) *leaseHold {
	if !s.cfg.LeaseReleaseWhenIdle || s.cfg.SessionLease == nil {
		return nil
	}
	s.mu.Lock()
	holds := s.leaseHolds[id]
	if holds == nil {
		holds = &leaseHoldCount{}
		s.leaseHolds[id] = holds
	}
	holds.holds++
	s.mu.Unlock()
	return &leaseHold{s: s, id: id}
}

// end ends the hold for a caller that does not hold runEntryMu for its session.
func (h *leaseHold) end() {
	if h.drop() {
		h.s.releaseLeaseIfSettled(h.id)
	}
}

// endLocked ends the hold for a caller that holds runEntryMu for its session.
func (h *leaseHold) endLocked() {
	if h.drop() {
		h.s.releaseLeaseIfSettledLocked(h.id)
	}
}

// drop removes the hold and reports whether it was the session's last one with
// a release asked for while it was taken.
func (h *leaseHold) drop() bool {
	if h == nil || !h.ended.CompareAndSwap(false, true) {
		return false
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	holds := h.s.leaseHolds[h.id]
	if holds == nil {
		return false
	}
	holds.holds--
	if holds.holds > 0 {
		return false
	}
	delete(h.s.leaseHolds, h.id)
	return holds.releaseWanted
}

// acquireControlLease acquires the session lease for a control that may end
// without starting a run, and reports whether this call took it: the lease was
// not held here before. Such a control gives back only a lease it took, so an
// inspection, a refused control or a failed acquire (during Drain, for example)
// never releases a lease something else on this process holds. The caller holds
// runEntryMu for id.
func (s *Service) acquireControlLease(ctx context.Context, id session.SessionID) (took bool, err error) {
	s.mu.Lock()
	_, preHeld := s.heldLeases[id]
	s.mu.Unlock()
	if err := s.acquireLease(ctx, id); err != nil {
		return false, err
	}
	s.mu.Lock()
	_, held := s.heldLeases[id]
	s.mu.Unlock()
	return !preHeld && held, nil
}

// staleSessionWindow is the staleness age horizon for a persisted "running"
// snapshot (issue #475): a snapshot younger than this is never a candidate,
// regardless of any liveness signal (mirrors
// internal/adapter/scheduler/scheduler.go's staleFireWindow/staleFireThreshold
// idiom — a package var so a test can shrink it). It exists because it is the
// ONLY defense that covers subagent-*/parallel-*/team-* child sessions at all:
// IsLive's own doc comment says it never knows about engine children, so a
// liveness-only oracle would be blind to exactly the population issue #475's
// confirmed bug came from. It is also why this whole design is honestly
// "last-write-wins narrowed by a window," not atomic — Store.Save has no
// fencing/CAS, so nothing here actually stops an already-in-flight e.save from
// a genuinely live run landing after a sweep's repair; the wide age window is
// the only thing making that acceptable.
var staleSessionWindow = 30 * time.Minute

// staleTrialLeaseSuffix names this process's OWN trial-Acquire owner for
// SessionStale's secondary lease refinement — suffixed onto the real
// s.cfg.LeaseOwner (never a new unrelated string) so the trial is
// self-attributable in lease-backend diagnostics.
const staleTrialLeaseSuffix = "-stale-trial"

// SessionStale reports whether meta's persisted StateRunning snapshot is a
// crash-orphan (issue #475) rather than a genuinely in-flight run. It decides;
// it does not write — SettleIfStale performs the actual repair once a caller
// has decided a candidate is stale. Exported for internal/app's composition-
// level sweep (Step 4) to consume, mirroring IsLive/Diagnostics.
//
// The order matters and mirrors internal/adapter/scheduler/scheduler.go's
// shouldReconcileStaleFire/isPriorFireLive (age gate first, lease as a
// secondary refinement, trial lease released immediately, never held across
// a write) — an earlier draft of this fix inverted that order and is why the
// design history in the accompanying plan calls this out explicitly:
//
//  1. Age horizon (staleSessionWindow) is a HARD PRECONDITION: a fresh
//     snapshot is never stale, no matter what liveness/lease signals say.
//  2. IsLive(id): a same-process live run is never stale.
//  3. If a port.SessionLease is wired, a bounded TRIAL Acquire is the
//     secondary refinement:
//     - ErrLeaseHeld, but s.heldLeases[id] shows THIS process already holds
//     the REAL lease for id: that is the self-held-lease correction — a
//     run that died without releasing its own lease is evidence of
//     staleness, not liveness. Treat it as stale.
//     - ErrLeaseHeld otherwise (a genuinely different, live owner holds it):
//     not stale.
//     - success (nobody held it): release the trial immediately (this
//     function only decides; it never holds a lease across the caller's
//     later write) and report stale.
//     - ErrLeaseUnsupported: sticky-disable the WHOLE sweep for the process
//     lifetime (see LeaseSweepDisabled) rather than silently falling back
//     to local-only liveness for this one candidate — the fallback would
//     reintroduce the exact cross-replica unsoundness the lease branch
//     exists to prevent, for the one backend where this error is actually
//     reachable. Report not stale.
//     - any other error/timeout: fail-safe, not stale.
//  4. No lease wired at all: age + IsLive is the complete policy — a
//     not-live, past-window candidate IS stale (the single-process/file-
//     storage default path).
func (s *Service) SessionStale(ctx context.Context, meta port.SessionMeta) bool {
	// 1. Age horizon — a hard precondition, checked before anything else.
	if s.cfg.Now().Sub(meta.ModifiedAt) < staleSessionWindow {
		return false
	}
	// 2. Local liveness.
	if s.IsLive(meta.ID) {
		return false
	}
	// No lease wired: age + IsLive is the complete policy.
	if s.cfg.SessionLease == nil {
		return true
	}
	s.mu.Lock()
	disabled := s.leaseSweepDisabled
	s.mu.Unlock()
	if disabled {
		return false
	}
	free, held := s.leaseTrial(ctx, meta.ID, "session staleness sweep")
	if held != nil {
		// The self-held-lease correction: ErrLeaseHeld against our OWN trial
		// call (a different owner string than the real hold, so the backend
		// sees a genuine conflict) is NOT evidence of a live peer when this
		// process itself is the one holding the real lease — it is evidence
		// this process's own prior run died without releasing it.
		s.mu.Lock()
		_, selfHeld := s.heldLeases[meta.ID]
		s.mu.Unlock()
		return selfHeld
	}
	return free
}

// leaseTrial performs a bounded TRIAL Acquire+immediate-Release against the
// real lease backend, proving whether id's lease is genuinely free right now
// — the refinement SHARED by SessionStale (StateRunning crash-orphan
// detection) and ReconcileLeaseLossTombstone (issue #1334's awaiting/
// cancelled tombstone clearing). Both trial owners use the SAME suffixed
// owner string (staleTrialLeaseSuffix, never a new unrelated string) so a
// trial is self-attributable in lease-backend diagnostics, and neither ever
// holds the trial lease across the caller's later decision — a successful
// trial releases immediately, so there is nothing to hold across a write.
//
// held is non-nil ONLY for a genuine port.ErrLeaseHeld: the caller decides
// what that means for ITS OWN bookkeeping — SessionStale's self-held-lease
// correction consults s.heldLeases to distinguish "this process's own prior
// run died without releasing it" (stale) from "a genuinely different live
// owner holds it" (not stale); ReconcileLeaseLossTombstone simply leaves its
// tombstone in place either way, since by definition it already knows this
// process lost the lease. leaseTrial itself makes no ownership judgement on
// ErrLeaseHeld. Every OTHER outcome is folded into (false, nil) so both
// callers stay one switch shorter: ErrLeaseUnsupported stickily disables the
// sweep for the process lifetime (logged once via logCtx), and any other
// error/timeout is a fail-safe WARN (never treat ambiguity as free). Only
// free==true (nobody held it) is safe to act on.
func (s *Service) leaseTrial(ctx context.Context, id session.SessionID, logCtx string) (free bool, held error) {
	trialCtx, cancel := context.WithTimeout(ctx, leaseAcquireTimeout)
	lease, err := s.cfg.SessionLease.Acquire(trialCtx, id, s.cfg.LeaseOwner+staleTrialLeaseSuffix)
	cancel()
	switch {
	case errors.Is(err, port.ErrLeaseHeld):
		return false, err
	case errors.Is(err, port.ErrLeaseUnsupported):
		s.mu.Lock()
		firstTime := !s.leaseSweepDisabled
		s.leaseSweepDisabled = true
		s.mu.Unlock()
		if firstTime {
			s.cfg.Diagnostics.Log(ctx, port.LevelInfo, logCtx+": lease backend does not support leasing; disabling the sweep",
				"owner", s.cfg.LeaseOwner)
		}
		return false, nil
	case err != nil:
		// Infra error or timeout — fail-safe: never treat ambiguity as free.
		s.cfg.Diagnostics.Log(ctx, port.LevelWarn, logCtx+": trial lease acquire failed; treating as not free (fail-safe)",
			"session", string(id), "err", err.Error())
		return false, nil
	}
	// Success: nobody held it. Release the trial immediately — this function
	// only decides, it performs no write, so there is nothing to hold across
	// the caller's later action.
	relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), leaseAcquireTimeout)
	if relErr := s.cfg.SessionLease.Release(relCtx, lease); relErr != nil {
		// A leaked trial silently pins the lease until its own TTL expiry with
		// no diagnostic explaining the delay — worth one WARN even though the
		// caller's decision (free==true) already went through.
		s.cfg.Diagnostics.Log(ctx, port.LevelWarn, logCtx+": trial lease release failed; it will pin until TTL expiry",
			"session", string(id), "err", relErr.Error())
	}
	relCancel()
	return true, nil
}

// LeaseSweepDisabled reports whether SessionStale has stickily disabled the
// staleness sweep for the process lifetime (an ErrLeaseUnsupported backend).
// Exported for internal/app's Step 4 sweep to check before scanning, mirroring
// SessionStale/IsLive/Diagnostics.
func (s *Service) LeaseSweepDisabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leaseSweepDisabled
}

// SettleIfStale repairs a session id that a caller has ALREADY decided is
// stale (via SessionStale): it loads the raw snapshot, re-checks
// State==StateRunning and !IsLive(id) (closing the TOCTOU between whatever
// decided staleness and this load — the snapshot may have moved on since, or
// a genuinely live run may have started in the gap), and if it is genuinely
// still running and not locally live, abandons it via Session.Abandon() and
// persists the repair. It performs NO staleness decision of its own.
//
// This is the SWEEP's (Step 4) repair path ONLY: the sweep discovers a
// candidate id from a metadata scan with no in-memory session for it, so it
// must Load fresh from the store. A caller that already holds an in-memory
// *session.Session (Step 3's run-entry funnel, `loadAndReopen`) must NOT call
// this function — repairing the on-disk copy via a fresh Load would leave the
// funnel's OWN in-memory sess (already loaded, about to be handed to
// engine.Run) untouched and still carrying its unpaired tool_use, so the
// HTTP-400 this whole fix exists to prevent would survive unnoticed. The
// funnel instead calls sess.Abandon() + Store.Save directly on the session it
// already holds.
//
// Returns whether it actually settled something (false, nil is the honest
// no-op result for a session that already moved on, e.g. a race with a
// genuinely live re-entry or a peer's own settle).
func (s *Service) SettleIfStale(ctx context.Context, id session.SessionID) (bool, error) {
	if !staleReconcileAuthorized(ctx) {
		return false, ErrManagementUnauthorized
	}
	// Authorization precedes caller-selected coordination. Revalidation after
	// runEntryMu and the maintenance mutation lease prevents an advisory stale
	// scan from becoming a durable grant.
	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		return false, fmt.Errorf("server: load session for stale settle: %w", err)
	}
	if s.cfg.OwnershipEnforced && sess.Owner == nil {
		return false, nil
	}
	if !staleMaintenanceSessionCandidate(sess) {
		return false, nil
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if s.IsLive(id) {
		return false, nil
	}
	release, err := s.acquireMutationLeaseForStaleSettle(ctx, id)
	if err != nil {
		return false, err
	}
	defer release()
	sess, err = s.cfg.Store.Load(ctx, id)
	if err != nil {
		return false, fmt.Errorf("server: reload session for stale settle: %w", err)
	}
	if s.cfg.OwnershipEnforced && sess.Owner == nil || !staleMaintenanceSessionCandidate(sess) || s.IsLive(id) {
		return false, nil
	}
	if err := sess.Abandon(); err != nil {
		return false, fmt.Errorf("server: abandon stale running session: %w", err)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return false, fmt.Errorf("server: persist abandoned session: %w", err)
	}
	return true, nil
}

// LostOwnershipCandidates returns the ids this process currently holds a
// lease-loss tombstone for (lostOwnership, set by onLeaseLost). It is an
// in-memory snapshot of Service's OWN bookkeeping, NOT a store-wide scan:
// lostOwnership is already scoped to exactly the ids this process itself
// definitively lost, so there is no risk of the unbounded Acquire fan-out a
// store-wide scan of every awaiting/cancelled session would cause — those are
// the STEADY STATE for huge numbers of ordinary finished sessions (issue
// #1334). Exported for internal/app's composition-level sweep, mirroring
// StaleRunningCandidates.
func (s *Service) LostOwnershipCandidates(ctx context.Context) ([]session.SessionID, error) {
	if !staleReconcileAuthorized(ctx) {
		return nil, ErrManagementUnauthorized
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lostOwnership) == 0 {
		return nil, nil
	}
	ids := make([]session.SessionID, 0, len(s.lostOwnership))
	for id := range s.lostOwnership {
		ids = append(ids, id)
	}
	return ids, nil
}

// ReconcileLeaseLossTombstone is StaleRunningCandidates/SettleIfStale's
// counterpart for the OTHER shape issue #1334 fixes: onLeaseLost drives the
// session OUT of StateRunning as part of handling the loss — to awaiting via
// the preserveAwaiting branch, or eventually to cancelled via run.Cancel() —
// so the StateRunning-only staleness sweep above can never rediscover it, and
// the lostOwnership tombstone (by design a PERMANENT fail-fast for every
// ordinary caller, see lostOwnership's own doc comment) would otherwise clear
// only via CloseSession or a process restart, regardless of whether the
// original loss was a genuine takeover or a false positive.
//
// Unlike SettleIfStale/acquireMutationLeaseForStaleSettle this performs NO
// session-state repair and installs NO renewer: an awaiting/cancelled session
// has no run currently driving it (HOLD-FOR-SESSION-LIFE is tied to an active
// run), so re-acquiring and holding the lease here would leak it. Instead this
// is a bounded TRIAL Acquire immediately released — proof the lease is
// genuinely free, nothing ever held across the call — mirroring SessionStale's
// own trial-lease refinement (same owner suffix, same fail-safe-on-any-
// ambiguity posture: ErrLeaseHeld, a real Acquire error, or an unsupported
// backend all leave the tombstone untouched; only a successful trial proves
// the backend record is free, whether because a peer genuinely released it or
// because it simply expired once this process's renewer stopped ticking after
// the loss — Renew's ErrLeaseHeld cannot distinguish the two, so real time
// passing is what makes a re-Acquire safe, exactly as
// acquireMutationLeaseForStaleSettle's doc explains for the StateRunning
// case). Clearing the tombstone only unblocks the NEXT genuine run-entry
// (StartRunContent / ApproveRun's resumeFromAwaiting); that entry's own
// loadAndReopen/resumeFromAwaiting still performs the actual session-state
// repair (Interrupt for cancelled; the awaiting resume machinery for
// awaiting) exactly as it always has — this function never touches session
// state, only the local lease bookkeeping that was blocking it.
//
// Reports whether it actually cleared the tombstone (false, nil is the honest
// no-op for "still held" / "already cleared by a concurrent caller"/"no
// tombstone for this id"). Exported for internal/app's composition-level
// sweep, mirroring SessionStale/SettleIfStale/StaleRunningCandidates.
//
// CloseSession can no longer interleave WITHIN this call: closeSessionLocal
// (its one tombstone-clearing chokepoint) now also takes leaseLossMu for id,
// so a concurrent close either completes entirely before this call starts or
// blocks until this call's whole trial (Acquire + Release + tombstone-clear)
// has finished — never mid-trial (issue #1334 panel follow-up; closeSessionLocal's
// own doc comment has the lock-order rationale). The pre-trial and post-trial
// re-checks of s.lostOwnership below are kept anyway as defense in depth
// (e.g. a concurrent caller that legitimately re-acquired for real between the
// checks), each still re-reading under s.mu, the same "last write wins,
// re-verified under the lock" posture SettleIfStale documents for its own
// TOCTOU window.
//
// The trial Acquire below is additionally serialized against onLeaseLost's
// real Release for the same id via leaseLossMu (its own doc comment has the
// full rationale): held for this function's ENTIRE body, so the trial can
// never overlap a same-id Release still in flight.
func (s *Service) ReconcileLeaseLossTombstone(ctx context.Context, id session.SessionID) (bool, error) {
	if !staleReconcileAuthorized(ctx) {
		return false, ErrManagementUnauthorized
	}
	if s.cfg.SessionLease == nil {
		return false, nil
	}

	unlock := s.leaseLossMu.lock(id)
	defer unlock()

	s.mu.Lock()
	if s.leaseDisabled {
		s.mu.Unlock()
		return false, nil
	}
	if _, lost := s.lostOwnership[id]; !lost {
		s.mu.Unlock()
		return false, nil
	}
	if h, held := s.heldLeases[id]; held && h.valid {
		// A concurrent caller already re-acquired for real; nothing to do.
		s.mu.Unlock()
		return false, nil
	}
	disabled := s.leaseSweepDisabled
	s.mu.Unlock()
	if disabled {
		return false, nil
	}

	free, held := s.leaseTrial(ctx, id, "lease-loss tombstone reconcile")
	if held != nil || !free {
		// Still genuinely held (a live peer, or this process's own
		// not-yet-expired record from before the loss was declared), or the
		// trial declined ambiguously (leaseTrial already logged the
		// unsupported/error case) — leave the tombstone; the next sweep pass
		// re-checks.
		return false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, lost := s.lostOwnership[id]; !lost {
		return false, nil // a concurrent caller (CloseSession, another pass) already cleared it.
	}
	if h, held := s.heldLeases[id]; held && h.valid {
		return false, nil // a concurrent real acquire won the race while our trial ran.
	}
	delete(s.lostOwnership, id)
	if h, held := s.heldLeases[id]; held && !h.valid {
		// Stale local bookkeeping left behind by onLeaseLost's preserveAwaiting
		// branch — clear it too, or acquireLeaseCore's separate
		// heldLeases-held-but-invalid check would still hard-refuse the very
		// next real Acquire attempt even with the tombstone gone.
		delete(s.heldLeases, id)
	}
	return true, nil
}

func (s *Service) cleanupRunAdmission(id session.SessionID, st *runState, promoted *bool) {
	if *promoted {
		return
	}
	s.cancelRegisteredRunState(id, st, nil, true)
	s.teardownExecution(st)
	s.removeRunState(id, st)
}

// beginRunAdmission installs a cancellable provisional lifecycle before lease
// acquisition or engine construction. resumeAdmission marks the awaiting-resume
// path so concurrent approvals wait for its resumeMu transaction to promote.
// The caller holds runEntryMu for id.
func (s *Service) beginRunAdmission(parent context.Context, id session.SessionID, sess *session.Session, resumeAdmission bool) (*runState, context.Context, error) {
	// Every run entry (prompt, approval resume, plan continuation, retry) passes
	// here before any lease, engine, provider, or tool work.
	if err := s.admitStoredMode(sess); err != nil {
		return nil, nil, err
	}
	operationRelease := func() {}
	if s.cfg.OperationPin != nil {
		var err error
		parent, operationRelease, err = s.cfg.OperationPin(parent)
		if err != nil {
			return nil, nil, err
		}
		if operationRelease == nil {
			operationRelease = func() {}
		}
	}
	ctx, cancel := context.WithCancel(parent)
	st := &runState{sess: sess, admissionCancel: cancel, operationRelease: operationRelease, settled: make(chan struct{}), resumeAdmission: resumeAdmission, titleRevision: sess.TitleRevision}
	s.mu.Lock()
	if s.draining.Load() {
		s.mu.Unlock()
		cancel()
		operationRelease()
		return nil, nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	if _, exists := s.runs[id]; exists {
		s.mu.Unlock()
		cancel()
		operationRelease()
		return nil, nil, fmt.Errorf("%w: session %q already has an active run", ErrFailedPrecondition, id)
	}
	s.runs[id] = st
	s.mu.Unlock()
	return st, ctx, nil
}

func (s *Service) releaseSettledInstructionSnapshotLocked(id session.SessionID, st *runState) {
	// A cancelled local run can leave a durable approval parked for resume.
	preserveAwaiting := st.awaiting.Load() && st.sess.State == session.StateCancelled
	if entry, ok := s.instructionSnapshots[id]; ok && entry.incarnation == st.sess.Incarnation() && !preserveAwaiting && (st.sess.State == session.StateIdle || st.sess.State.IsTerminal()) {
		// Keep examined absence/errors while parked or alongside retained text,
		// but do not charge settled guidance-free sessions for load metadata.
		if !slices.ContainsFunc(entry.snapshot.Scopes, func(scope session.InstructionScope) bool { return scope.Text != "" }) {
			delete(s.instructionSnapshots, id)
		}
	}
}

func (s *Service) removeRunState(id session.SessionID, st *runState) {
	removeCapability := false
	var stopRunContext context.CancelFunc
	var releaseOperation func()
	var abandonedContinuation *planContinuation
	var abandonedRun *agent.Run
	s.mu.Lock()
	if s.runs[id] == st {
		if st.run != nil && st.run.Outcome() != agent.RunOutcomeUnknown {
			s.publishLiveInstructionsLocked(st.sess)
		}
		s.releaseSettledInstructionSnapshotLocked(id, st)
		delete(s.runs, id)
		abandonedContinuation = st.planContinuation
		abandonedRun = st.run
		st.planContinuation = nil
		stopRunContext = st.runContextStop
		st.runContextStop = nil
		releaseOperation = st.operationRelease
		st.operationRelease = nil
		st.settledOnce.Do(func() { close(st.settled) })
		removeCapability = st.removeCapabilityOnSettle
		if h := s.heldLeases[id]; h != nil && !h.valid {
			delete(s.heldLeases, id)
			removeCapability = true
		}
	}
	s.mu.Unlock()
	if abandonedContinuation != nil {
		// A removal outside the terminal transfer still owns its reservation.
		// Release it exactly once, including shutdown and other teardown paths.
		if abandonedRun != nil && abandonedRun.Outcome() == agent.RunOutcomeCompleted {
			if stop, ok := st.sess.RecordedStopReason(); ok && stop == session.StopPlanApproved {
				s.recordPlanContinuationFailure(abandonedContinuation.ctx, id, abandonedContinuation)
			}
		}
		abandonedContinuation.release(s)
	}
	if stopRunContext != nil {
		stopRunContext()
	}
	if releaseOperation != nil {
		releaseOperation()
	}
	if removeCapability {
		s.cfg.MutationCapability.Remove(id)
	}
}

// promoteRunAdmission atomically validates the exact hold and drain gate while
// launching the engine. Holding s.mu orders launch against loss and drain.
func (s *Service) promoteRunAdmission(id session.SessionID, st *runState, stop context.CancelFunc, launch func() *agent.Run) (*agent.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[id] != st || st.cancelling || s.draining.Load() {
		return nil, fmt.Errorf("%w: %q", ErrUnavailable, id)
	}
	if err := s.validateHeldLeaseLocked(id); err != nil {
		return nil, err
	}
	// The launch fence also covers the admitted mode: the aggregate about to
	// execute is st.sess, whatever reload last replaced it.
	if err := s.admitStoredMode(st.sess); err != nil {
		return nil, err
	}
	run := launch()
	st.run = run
	st.runContextStop = stop
	st.admissionCancel = nil
	return run, nil
}

// deregister removes the in-flight run for id (only if it is still the one
// recorded, so a later run for the same session is never clobbered).
func (s *Service) deregister(id session.SessionID, run *agent.Run) {
	s.mu.Lock()
	st := s.runs[id]
	matches := st != nil && st.run == run
	s.mu.Unlock()
	if matches {
		s.removeRunState(id, st)
	}
}

func (s *Service) acquireExecution(ctx context.Context, st *runState, sess *session.Session, runID string, fallback tool.Environment) (tool.Environment, error) {
	access := s.cfg.ExecutionAccess
	if access == nil || !access.Applies(sess.EnvironmentRef) {
		return fallback, nil
	}
	handle, err := access.AcquireRun(ctx, ExecutionRunRequest{Ref: sess.EnvironmentRef, Principal: sess.Owner, BindingID: sess.ID, RunID: runID})
	if err != nil {
		return tool.Environment{}, err
	}
	env := handle.Environment()
	if env.Ref() != sess.EnvironmentRef || env.Workspace() == nil {
		_ = handle.Release(context.WithoutCancel(ctx))
		return tool.Environment{}, ErrInvalidPlacementBinding
	}
	if env, err = s.withoutWithheldRunner(sess, env); err != nil {
		_ = handle.Release(context.WithoutCancel(ctx))
		return tool.Environment{}, ErrInvalidPlacementBinding
	}
	if env, err = s.withSessionReadLedger(sess.ID, env); err != nil {
		_ = handle.Release(context.WithoutCancel(ctx))
		return tool.Environment{}, err
	}
	st.executionMu.Lock()
	if st.executionClosed {
		st.executionMu.Unlock()
		_ = handle.Release(context.WithoutCancel(ctx))
		return tool.Environment{}, ErrPlacementUnavailable
	}
	st.execution = handle
	st.executionMu.Unlock()
	return env, nil
}

// withSessionReadLedger replaces env's ledger with the configured durable
// ledger for session id, so read evidence outlives the placement or run that
// produced env. Without SessionReadLedger, env is returned unchanged.
func (s *Service) withSessionReadLedger(
	id session.SessionID, env tool.Environment,
) (tool.Environment, error) {
	if s.cfg.SessionReadLedger == nil {
		return env, nil
	}
	ledger := s.cfg.SessionReadLedger(id)
	if ledger == nil {
		return tool.Environment{}, fmt.Errorf("%w: session read-ledger factory returned nil",
			ErrConfig)
	}
	env, err := tool.NewEnvironment(env.Ref(), env.Workspace(), ledger, env.CommandRunner())
	if err != nil {
		return tool.Environment{}, fmt.Errorf("%w: bind session read ledger: %v", ErrConfig, err)
	}
	return env, nil
}

type executionRenewalDeadline interface {
	RenewalDeadline() time.Time
}

func executionRenewDelay(handle ExecutionRunHandle, now time.Time) (time.Duration, bool) {
	deadlineHandle, ok := handle.(executionRenewalDeadline)
	if !ok {
		return 20 * time.Second, true
	}
	remaining := deadlineHandle.RenewalDeadline().Sub(now)
	if remaining <= 300*time.Millisecond {
		return 0, false
	}
	delay := remaining / 3
	if delay > 20*time.Second {
		delay = 20 * time.Second
	}
	if delay < 100*time.Millisecond {
		delay = 100 * time.Millisecond
	}
	return delay, delay < remaining
}

func (s *Service) startExecutionRenewal(_ session.SessionID, st *runState, run *agent.Run) {
	st.executionMu.Lock()
	if st.execution == nil || st.executionClosed {
		st.executionMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.executionRenewCancel = cancel
	st.executionRenewDone = make(chan struct{})
	done := st.executionRenewDone
	handle := st.execution
	st.executionMu.Unlock()
	go func() {
		defer close(done)
		for {
			delay, usable := executionRenewDelay(handle, time.Now())
			if !usable {
				s.logDiscoveryError(context.Background(), "execution ownership renewal failed", errors.New("execution grant has insufficient time remaining"))
				run.Cancel()
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return
			case <-timer.C:
				remaining := 10 * time.Second
				if deadlineHandle, ok := handle.(executionRenewalDeadline); ok {
					remaining = time.Until(deadlineHandle.RenewalDeadline()) / 2
					if remaining <= 0 {
						run.Cancel()
						return
					}
				}
				renewCtx, stop := context.WithTimeout(ctx, remaining)
				err := handle.Renew(renewCtx)
				stop()
				if err != nil {
					s.logDiscoveryError(context.Background(), "execution ownership renewal failed", err)
					run.Cancel()
					return
				}
			}
		}
	}()
}

func (s *Service) teardownExecution(st *runState) {
	if st == nil {
		return
	}
	st.executionTeardown.Do(func() {
		st.executionMu.Lock()
		st.executionClosed = true
		cancelRenew := st.executionRenewCancel
		done := st.executionRenewDone
		handle := st.execution
		st.executionMu.Unlock()
		if cancelRenew != nil {
			cancelRenew()
		}
		if done != nil {
			<-done
		}
		if handle != nil {
			releaseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := handle.Release(releaseCtx); err != nil {
				s.logDiscoveryError(context.Background(), "execution ownership release failed", err)
			}
			cancel()
		}
	})
}

// FinishRun removes run from the in-flight registry for id. It is the EXPORTED
// counterpart of register that every wire adapter must call (typically via
// `defer`) once it has finished draining run.Events(), so a completed run does
// not leak in the registry. It is idempotent and only removes the entry if run
// is still the one recorded (a later run for the same session is never
// clobbered), so it is safe to call unconditionally after a drain.
func (s *Service) FinishRun(id session.SessionID, run *agent.Run) {
	if s.finishExactPlanRun(context.Background(), id, run) {
		return
	}
	s.mu.Lock()
	st := s.runs[id]
	matches := st != nil && st.run == run
	s.mu.Unlock()
	if !matches {
		return
	}
	parked := run.Outcome() == agent.RunOutcomeAuthorizationPending
	var pending session.PendingAuthorization
	var pendingOK bool
	var hold *leaseHold
	if parked {
		if st.sess != nil {
			pending, pendingOK = st.sess.PendingAuthorization()
		}
		// A run parked for external authorization keeps the lease; its expiry
		// timer and the continuation it resumes into are this process's. Hold it
		// from before the run leaves the registry until the timer is armed.
		hold = s.holdLease(id)
	}
	s.teardownExecution(st)
	s.removeRunState(id, st)
	s.clearGuardrailReviewDetails(id)
	if parked {
		s.scheduleAuthorizationExpiryHolding(id, pending, pendingOK, hold)
		return
	}
	// A proceed run that the server starts after this one (ApprovePlan, headless
	// auto-approve) holds the lease across the gap, so this release waits for it.
	// A plan run that settles at StopPlanApproved with nothing following, because
	// the client sends its own prompt or a durable approval is resumed elsewhere,
	// releases like any other run: the continuation then takes the lease again,
	// on this replica or another. See also finishExactPlanRun.
	s.releaseLeaseIfSettled(id)
}

// Subscribe registers a new per-session live event subscriber and returns a
// receive-only channel of session.Event plus an unsubscribe function. Every call
// to PublishSessionEvent for the given session id fans the event to ALL currently-
// registered subscribers. The channel carries a buffer of 64 events (matching
// a Run's own event buffer). When the channel is full, PublishSessionEvent DROPS
// the event (non-blocking drain-to-discard — a dead client never wedges the
// producer). The returned unsubscribe func is IDEMPOTENT (safe to call more than
// once, e.g. an explicit call plus a deferred one): it removes this subscription
// and closes the channel exactly once so the subscriber goroutine can exit
// cleanly.
//
// Subscribe's sole entry point is the gRPC StreamSessionLive wire handler — an
// UNTRUSTED boundary, not a trusted in-process caller. When OwnershipEnforced
// is set it authorizes via GetSession (issue #368) before registering a
// subscriber, so a caller who cannot load the session cannot observe its live
// events either; the check mirrors StreamSessionEvents exactly.
func (s *Service) Subscribe(ctx context.Context, id session.SessionID) (<-chan session.Event, func(), error) {
	if s.cfg.OwnershipEnforced {
		if _, err := s.GetSession(ctx, id); err != nil {
			return nil, nil, err
		}
	}
	ch := make(chan session.Event, 64)
	s.subMu.Lock()
	if s.subscriptionsClosed {
		close(ch)
		s.subMu.Unlock()
		return ch, func() {}, nil
	}
	s.subNextID++
	subID := s.subNextID
	if s.subscriptions[id] == nil {
		s.subscriptions[id] = make(map[int64]chan session.Event)
	}
	s.subscriptions[id][subID] = ch
	s.subMu.Unlock()

	var unsubOnce sync.Once
	unsub := func() {
		unsubOnce.Do(func() {
			s.subMu.Lock()
			defer s.subMu.Unlock()
			if m, ok := s.subscriptions[id]; ok && m[subID] == ch {
				delete(m, subID)
				if len(m) == 0 {
					delete(s.subscriptions, id)
				}
				close(ch)
			}
		})
	}
	return ch, unsub, nil
}

// PublishSessionEvent fans the event to every subscriber registered for the given
// session id. It is NON-BLOCKING: a full subscriber channel drops the event (the
// subscriber is dead/disconnected — drain-to-discard without wedging the producer).
// Events published here are the SAME events the run's own Events() channel carries
// (projection equivalence); the subscriber receives the raw session.Event, never a
// proto type. The loop stays storage-agnostic — it never calls this; the relay or
// the delivery driver (deliverFireResult) publishes.
func (s *Service) PublishSessionEvent(id session.SessionID, ev session.Event) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for _, ch := range s.subscriptions[id] {
		select {
		case ch <- ev:
		default:
			// drain-to-discard: the subscriber's channel is full — a dead
			// client that stopped draining. Drop the event without blocking.
		}
	}
}

// randomID returns a 128-bit random hex session id.
func randomID() session.SessionID {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return session.SessionID(hex.EncodeToString(b[:]))
}

// newRunOwner returns the owner startRunContentLocked records for a run it
// mints: the person who started it, the verified caller on the request that
// starts it (its company identity, as the ownership edge maps it). The owner
// is recorded with the run, so a resume, a later request, continues the run
// under the owner it started with rather than its own caller
// (docs/drafts/agent-identity/run-owner.md: one initiator per run). A request
// with no verified caller records no owner, so the run's gateway calls fail
// closed. A scheduled run's owner is its session's, the schedule's captured
// owner: with an identity broker, its run's broker session opens from the
// schedule's grant only for the owner recorded with the grant
// (ScheduledRun.admit).
func newRunOwner(ctx context.Context, sess *session.Session, purpose runPurpose) *session.Principal {
	if purpose == runPurposeScheduler {
		return sess.Owner
	}
	return session.PrincipalFromContext(ctx)
}

// RunContextInfo is what Config.RunContext receives for one run entry.
type RunContextInfo struct {
	// SessionID is the authoritative session of the entry. For a run entry the
	// context handed to the hook already names it as the causal root.
	SessionID session.SessionID
	// GovernanceRoot is the session's private governance root; "" when it has none.
	GovernanceRoot string
}

// decorateRunContext applies Config.RunContext to ctx. A nil hook, or a hook that
// returns a nil context, leaves ctx undecorated.
func (s *Service) decorateRunContext(ctx context.Context, id session.SessionID, governanceRoot string) context.Context {
	if s.cfg.RunContext == nil {
		return ctx
	}
	if decorated := s.cfg.RunContext(ctx, RunContextInfo{SessionID: id, GovernanceRoot: governanceRoot}); decorated != nil {
		return decorated
	}
	return ctx
}

// rootedRunContext is the context every server run entry hands to the engine: the
// authoritative session becomes the causal root (overwriting anything the caller's
// ctx carried), Config.RunContext decorates it (the host binds what it keys on the
// session, for example memory writes to the governance root), and last the
// session's current run, its ID and the owner recorded with it, becomes the main
// agent's run, which gateway calls and helper delegations name. The causal root
// and the run are set again after the hook, so a hook cannot replace either. A
// session with no run ID or no recorded run owner carries no run, so its gateway
// calls fail closed.
func (s *Service) rootedRunContext(ctx context.Context, sess *session.Session, governanceRoot string) context.Context {
	ctx = s.decorateRunContext(port.WithRootSessionID(ctx, sess.ID), sess.ID, governanceRoot)
	ctx = port.WithRootSessionID(ctx, sess.ID)
	if owner, ok := identityBrokerOwner(sess.RunOwner()); ok && sess.RunID() != "" {
		return agentcredential.WithRun(ctx, agentcredential.Run{ID: sess.RunID(), Owner: owner})
	}
	return agentcredential.WithRun(ctx, agentcredential.Run{})
}

// --- MCP inspection ----------------------------------------------------------
//
// These operations expose the connected MCP servers' resources/prompts and the
// resolved source inventory over the network surface. They are catalog-level
// (independent of any session/run). The provider is nil-safe: list operations
// degrade to empty, and the two operations that genuinely require a live
// provider (ReadMcpResource / GetMcpPrompt) return ErrNoMCPProvider.

// ListMcpResources returns the resource snapshots for server (empty = union of
// all servers). Returns nil with no provider configured.
func (s *Service) ListMcpResources(ctx context.Context, server string) ([]mcpapi.Resource, error) {
	if s.cfg.MCPProvider == nil {
		return nil, nil
	}
	res, err := s.cfg.MCPProvider.ListResources(ctx, server)
	if err != nil {
		return nil, classifyMCPError(err)
	}
	return res, nil
}

// ReadMcpResource reads a single resource by URI from the named server. server
// and uri must be non-empty; a nil provider yields ErrNoMCPProvider; an unknown
// server name yields ErrInvalidArgument; a read/transport fault on a known
// server yields ErrInternal.
func (s *Service) ReadMcpResource(ctx context.Context, server, uri string) (mcpapi.ResourceContents, error) {
	if server == "" || uri == "" {
		return mcpapi.ResourceContents{}, fmt.Errorf("%w: server and uri are required", ErrInvalidArgument)
	}
	if s.cfg.MCPProvider == nil {
		return mcpapi.ResourceContents{}, ErrNoMCPProvider
	}
	c, err := s.cfg.MCPProvider.ReadResource(ctx, server, uri)
	if err != nil {
		return mcpapi.ResourceContents{}, classifyMCPError(err)
	}
	return c, nil
}

// ListMcpPrompts returns the prompt snapshots for server (empty = union of all
// servers). Returns nil with no provider configured.
func (s *Service) ListMcpPrompts(ctx context.Context, server string) ([]mcpapi.Prompt, error) {
	if s.cfg.MCPProvider == nil {
		return nil, nil
	}
	ps, err := s.cfg.MCPProvider.ListPrompts(ctx, server)
	if err != nil {
		return nil, classifyMCPError(err)
	}
	return ps, nil
}

// GetMcpPrompt expands a named prompt with args on the named server. server and
// name must be non-empty; a nil provider yields ErrNoMCPProvider; an unknown
// server name yields ErrInvalidArgument; an unknown prompt, missing required
// arg, or other expansion fault on a known server yields ErrInternal.
func (s *Service) GetMcpPrompt(ctx context.Context, server, name string, args map[string]string) (mcpapi.PromptResult, error) {
	if server == "" || name == "" {
		return mcpapi.PromptResult{}, fmt.Errorf("%w: server and name are required", ErrInvalidArgument)
	}
	if s.cfg.MCPProvider == nil {
		return mcpapi.PromptResult{}, ErrNoMCPProvider
	}
	res, err := s.cfg.MCPProvider.GetPrompt(ctx, server, name, args)
	if err != nil {
		return mcpapi.PromptResult{}, classifyMCPError(err)
	}
	return res, nil
}

// classifyMCPError maps a provider error to the right service sentinel so the
// network surfaces can distinguish a client mistake from a downstream fault. An
// unknown-server name (mcpapi.ErrUnknownServer) is genuinely a client error →
// ErrInvalidArgument (InvalidArgument / HTTP 400). Anything else is a
// transport/protocol fault on a connected server → ErrInternal (Internal /
// HTTP 500). Empty-required-field validation is handled by the callers before
// the provider is consulted and stays InvalidArgument.
func classifyMCPError(err error) error {
	if errors.Is(err, mcpapi.ErrUnknownServer) {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	return fmt.Errorf("%w: %v", ErrInternal, err)
}

// ListMcpSources returns a detached cached published/pre-shadow inventory and
// reconciler status. It never consults an upstream source.
func (s *Service) ListMcpSources(_ context.Context) MCPSourceStatus {
	if s.cfg.MCPStatus != nil {
		cached := s.cfg.MCPStatus()
		cached.Sources = cloneMCPSourceInfos(cached.Sources)
		return cached
	}
	return MCPSourceStatus{Sources: cloneMCPSourceInfos(s.cfg.MCPSources)}
}

func cloneMCPSourceInfos(in []MCPSourceInfo) []MCPSourceInfo {
	out := make([]MCPSourceInfo, len(in))
	for i := range in {
		out[i] = in[i]
		out[i].Servers = append([]MCPServerInfo(nil), in[i].Servers...)
		out[i].Diagnostics = append([]string(nil), in[i].Diagnostics...)
	}
	return out
}

// ListToolHiveGroups derives the distinct, non-empty ToolHive groups from the
// same cached inventory as ListMcpSources. It considers only sources whose Kind
// is "toolhive". Output is sorted for deterministic results.
func (s *Service) ListToolHiveGroups(ctx context.Context) []string {
	seen := make(map[string]struct{})
	var groups []string
	for _, src := range s.ListMcpSources(ctx).Sources {
		if src.Kind != "toolhive" || src.Group == "" {
			continue
		}
		if _, ok := seen[src.Group]; ok {
			continue
		}
		seen[src.Group] = struct{}{}
		groups = append(groups, src.Group)
	}
	sort.Strings(groups)
	return groups
}

// ListAgents returns the resolved agent-definition snapshot (possibly empty).
// It is a pure read of the injected snapshot; no live discovery.
func (s *Service) ListAgents(_ context.Context) []*mecatlv1.AgentInfo {
	return s.cfg.Agents
}

// ListSkills returns the current skills inventory (possibly empty).
func (s *Service) ListSkills(ctx context.Context) []*mecatlv1.SkillInfo {
	defer s.beginSkillRead(ctx)()
	if s.cfg.LiveSkills != nil {
		return s.cfg.LiveSkills(ctx)
	}
	return s.cfg.Skills
}

// ListModels returns the resolved selectable-model inventory snapshot (possibly
// empty) — every available provider's catalog models, secret-free. When an
// on-demand refresher is installed (issue #262, R1.4) it is invoked FIRST
// (self-guarded: it decides which providers are stale and enforces its own
// cooldown) so a provider that just came back up is reflected on THIS call,
// with no restart; with no refresher installed (the byte-identical default)
// this is a pure read of the injected snapshot, exactly as before.
func (s *Service) ListModels(ctx context.Context) []*mecatlv1.ModelInfo {
	return s.ListModelSnapshot(ctx).Models
}

// ListModelSnapshot refreshes once, then captures models and statuses together.
func (s *Service) ListModelSnapshot(ctx context.Context) ModelSnapshot {
	if p := s.modelsRefresher.Load(); p != nil && *p != nil {
		(*p)(ctx)
	}
	if s.cfg.ModelInventory != nil {
		return s.cfg.ModelInventory.CurrentModelSnapshot()
	}
	return ModelSnapshot{Models: s.currentModels(), ProviderStatus: s.ProviderStatuses()}
}

// --- Soul + user-model inspection --------------------------------------------

// GetSoul returns the resolved soul (persona) snapshot (the build-time
// projection injected via Config.Soul). It is a pure read of that snapshot; no
// live re-read. When no soul source is wired it returns an empty snapshot
// (present=false), never nil, so the wire adapters always have a SoulInfo to
// serialize.
func (s *Service) GetSoul(_ context.Context) *mecatlv1.SoulInfo {
	if s.cfg.Soul == nil {
		return &mecatlv1.SoulInfo{}
	}
	return s.cfg.Soul
}

// UserModelEntry is the surface-agnostic listing metadata for one user-model
// fact (key + description, value omitted), mirroring tool.MemoryEntry's index
// shape. The Service exposes its own type so the wire adapters and the
// composition seam (UserModelLister) need not import the memory adapter.
type UserModelEntry struct {
	// Key is the entry's stable key.
	Key string
	// Description is the entry's one-line description.
	Description string
}

// UserModelLister enumerates the CURRENT user-model entries (key + description,
// value omitted). It is the composition-injected seam backing GetUserModel: the
// composition root closes over the user-model store's Index so a fetch reflects
// the live store state. It is read-only.
type UserModelLister interface {
	// List returns the user-model entries, key-sorted, or an error on a genuine
	// store fault.
	List(ctx context.Context) ([]UserModelEntry, error)
}

// UserModelInspector is the optional exact-entry detail capability. Keeping it
// separate preserves base-only/old remote list compatibility.
type UserModelInspector interface {
	Inspect(ctx context.Context, key string) (tool.MemoryRecord, bool, error)
}

const maxUserModelHistory = 16

// GetUserModel returns the CURRENT user-model entries (a live read of the wired
// lister) plus aggregate size + hash over the rendered "key — description" rows.
// A nil lister (user model disabled) yields an empty response. A store fault is
// returned as ErrInternal so the wire adapters surface it distinctly.
func (s *Service) GetUserModel(ctx context.Context) (*mecatlv1.GetUserModelResponse, error) {
	if s.cfg.UserModel == nil {
		return &mecatlv1.GetUserModelResponse{}, nil
	}
	entries, err := s.cfg.UserModel.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: list user model: %v", ErrInternal, err)
	}
	out := make([]*mecatlv1.UserModelEntry, 0, len(entries))
	var agg strings.Builder
	for _, e := range entries {
		description := e.Description
		if tool.SecretShapedMemoryValue(e.Key, description) {
			description = "[withheld: secret-shaped memory description]"
		}
		key := userModelWireText(e.Key)
		description = userModelWireText(description)
		out = append(out, &mecatlv1.UserModelEntry{Key: key, Description: description})
		agg.WriteString(key)
		agg.WriteByte('\t')
		agg.WriteString(description)
		agg.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(agg.String()))
	return &mecatlv1.GetUserModelResponse{
		Entries:   out,
		SizeBytes: int64(agg.Len()),
		Sha256:    hex.EncodeToString(sum[:]),
	}, nil
}

// GetUserModelDetail returns one exact entry without exposing a mutation path.
// Base-only listers honestly return nil detail.
func (s *Service) GetUserModelDetail(ctx context.Context, key string) (*mecatlv1.UserModelDetail, error) {
	inspector, ok := s.cfg.UserModel.(UserModelInspector)
	if !ok || key == "" {
		return nil, nil
	}
	record, found, err := inspector.Inspect(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("%w: inspect user model: %v", ErrInternal, err)
	}
	if !found {
		return nil, nil
	}
	revisions := record.Revisions
	if len(revisions) > maxUserModelHistory {
		revisions = revisions[len(revisions)-maxUserModelHistory:]
	}
	history := make([]*mecatlv1.UserModelRevision, len(revisions))
	for i, revision := range revisions {
		history[i] = toProtoUserModelRevision(revision)
	}
	return &mecatlv1.UserModelDetail{Current: toProtoUserModelRevision(record.Current), History: history, HistoryAvailable: record.Current.Version != ""}, nil
}

func toProtoUserModelRevision(revision tool.MemoryRevision) *mecatlv1.UserModelRevision {
	value := revision.Value
	if tool.SecretShapedMemoryValue(revision.Key, value) {
		value = "[withheld: secret-shaped memory value]"
	}
	description := revision.Description
	if tool.SecretShapedMemoryValue(revision.Key, description) {
		description = "[withheld: secret-shaped memory description]"
	}
	out := &mecatlv1.UserModelRevision{Key: userModelWireText(revision.Key), Value: userModelWireText(value), Description: userModelWireText(description), Version: userModelWireText(string(revision.Version)), Status: userModelWireText(string(revision.Status)), Writer: userModelWireText(string(revision.Writer)), Origin: userModelWireText(string(revision.Origin)), SourceSessionId: userModelWireText(revision.Source.SessionID), SourceProposalId: userModelWireText(revision.Source.ProposalID)}
	if !revision.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(revision.UpdatedAt)
	}
	return out
}

func userModelWireText(value string) string {
	return tool.CanonicalMemoryText(value)
}

// --- Slash command discovery -------------------------------------------------

// Command is the surface-agnostic listing metadata for one slash command (name +
// short description), mirroring prompt.Command. The Service exposes its own type
// so wire adapters need not import the prompt domain package directly.
type Command struct {
	// Name is the command's invocation name (without the leading "/").
	Name string
	// Description is a short, capped one-line summary for the palette.
	Description string
}

// CommandSourceBinding supplies live listing and expansion from one resolved source.
type CommandSourceBinding interface {
	prompt.CommandExpander
	prompt.CommandLister
}

// ErrCommandBindingRetired requires explicit authorized activation, never an ordinary borrow.
var ErrCommandBindingRetired = errors.New("harness command binding is retired")

// CommandSourceResolver owns per-session command source generations. Borrow
// returns an authoritative binding plus a mandatory release function; callers
// must release exactly once after all instruction/command/skill operations using
// that generation finish. Activate is the owner-authorized reload path and must
// create a fresh generation after retirement. Retire bars new borrows for only
// the current generation while already-borrowed engines drain.
type CommandSourceResolver interface {
	Borrow(context.Context, session.SessionID, *session.Principal, string) (CommandSourceBinding, func(), error)
	Activate(context.Context, session.SessionID, *session.Principal, string) error
	Retire(session.SessionID)
}

// executionWorkspaceCommandSourceResolver is the optional internal capability path
// used only when a selected registration explicitly consumes execution files.
type executionWorkspaceCommandSourceResolver interface {
	BorrowWithExecutionWorkspace(context.Context, session.SessionID, *session.Principal, string, ExecutionWorkspaceAcquirer) (CommandSourceBinding, func(), error)
	ActivateWithExecutionWorkspace(context.Context, session.SessionID, *session.Principal, string, ExecutionWorkspaceAcquirer) error
}

// --- Worktree discovery (provider-private) -----------------------------------

// Worktree is one discovered git worktree of a repo, mirroring the proto Worktree
// message (a `git worktree list --porcelain` record). The Service exposes its own
// proto-free type so the wire adapters and the composition seam (WorktreeLister)
// need not import the proto package directly.
type Worktree struct {
	// Path is the absolute working-tree path (the value handed to
	// CreateSessionRequest.workspace to bind a session to this worktree).
	Path string
	// Branch is the checked-out ref name; empty for a detached HEAD.
	Branch string
	// Head is the commit SHA the worktree is at.
	Head string
	// Bare is true for a bare worktree.
	Bare bool
}

// WorktreeLister enumerates the git worktrees of the repo rooted at root. It is
// the composition-injected discovery seam backing ListWorktrees (the client's
// /worktrees overlay): the composition root supplies an osfs-backed implementation
// that shells out to `git worktree list --porcelain` with a scrubbed env,
// trust-gated; a no-FS/cloud deployment (or an untrusted workspace) leaves it nil.
// It is read-only and nil-safe: when nil, ListWorktrees returns an empty list and
// ServerCapabilities.worktrees is false. It NEVER performs a live model/network
// call and never mutates anything.
type WorktreeLister interface {
	// List returns the worktrees of the repo at root (the main worktree first, in
	// `git worktree list` order), or an error on a genuine discovery fault. An
	// untrusted/non-repo root yields an empty slice, NOT an error (fail-soft).
	List(ctx context.Context, root string) ([]Worktree, error)
}

// --- Stored-session inventory (issue #245) --------------------------

// SessionSummary is one stored session's picker metadata — id, timestamps,
// state, turn count, and the resolved model id. It carries NO conversation
// content: it is the cheap row a client renders in an "open existing session"
// picker. The Service exposes its own proto-free type so the wire adapters
// (toProtoSessionSummaries) and any in-process consumer need not import the
// proto package. `model_id` is a bare opaque string (NOT a full ResolvedModel)
// to keep the picker row cheap and provider-neutral.
type SessionSummary struct {
	// SessionID is the stored session's id.
	SessionID string
	// ModifiedAtUnix is the last-write timestamp in Unix seconds (the
	// PrunableStore row mtime; the sort key for the picker).
	ModifiedAtUnix int64
	// State is the persisted lifecycle state (idle/running/awaiting/completed/...).
	// Empty when the snapshot could not be loaded (a corrupt store row still
	// surfaces its id/mtime).
	State string
	// Turns is the persisted model-call count. Zero when the snapshot could not
	// be loaded.
	Turns int
	// ProviderID is the persisted provider id this session ran on, or empty for
	// legacy rows or sessions without a provider label.
	ProviderID string
	// ModelID is the resolved model id this session ran on (bare string, no
	// provider context). Empty when the session never resolved a model or the
	// snapshot could not be loaded.
	ModelID string
	// ReasoningEffort is the effective reasoning-effort token for this session
	// (e.g. "auto", "low", ..., "max"), or empty for legacy rows.
	ReasoningEffort string
	// RequestedReasoningEffort is the requested reasoning-effort token when the
	// session's model steps down from it; empty otherwise.
	RequestedReasoningEffort string
	// CreatedAtUnix is the creation timestamp in Unix seconds. Zero when the
	// snapshot could not be loaded.
	CreatedAtUnix int64
	// Title is the human-readable session label (seeded once from the first
	// genuine user prompt, clamped to 120 runes). Populated from the snapshot
	// Title, or — when that is empty — from the lazy deriveTitle fallback
	// (walks the conversation for the first genuine user prompt). Empty for a
	// session with no genuine prompt.
	Title string
	// TitleProvenance reports whether the title is prompt-derived, operator-authored,
	// or legacy/unknown.
	TitleProvenance session.TitleProvenance
	// TitleMetadata is the bounded source-free title lifecycle projection.
	TitleMetadata session.TitlePayload
	// TokenUsage is the canonical durable accounting ledger for this row.
	TokenUsage map[session.UsageKind]session.TokenUsage
	// Placement is bounded display-only placement metadata.
	Placement session.PlacementMetadata
	// Owner is the verified caller the session is attributed to.
	Owner *session.Principal
	// Kind and Relationship are the durable trusted-producer taxonomy.
	Kind         session.SessionKind
	Relationship session.SessionRelationship
	// Activity is the content-free persisted-history projection, present only
	// when the configured pager proves it can round-trip atomically.
	Activity session.ActivityState
	// Capabilities and Reasons describe each public action valid for this row.
	// ReasonCode is the legacy aggregate public-chat reason.
	Capabilities SessionInventoryCapabilities
	Reasons      SessionInventoryActionReasons
	ReasonCode   CapabilityReason
}

// SessionInventoryCapabilities is the proto-free action posture for one row.
type SessionInventoryCapabilities struct {
	PublicChat              bool
	Inspect                 bool
	AuthoritativeTranscript bool
	ActivityReplay          bool
	CopyID                  bool
	ViewTranscript          bool
	Fork                    bool
	Rename                  bool
	Delete                  bool
}

// SessionInventoryActionReasons carries one closed reason for each disabled action.
type SessionInventoryActionReasons struct {
	PublicChat     CapabilityReason
	Inspect        CapabilityReason
	CopyID         CapabilityReason
	ViewTranscript CapabilityReason
	Fork           CapabilityReason
	Rename         CapabilityReason
	Delete         CapabilityReason
}

// CapabilityReason is a stable machine-readable explanation for a disabled
// inventory action.
type CapabilityReason string

const (
	// CapabilityReasonInspectOnlyKind means the session kind is available for
	// inspection but cannot be driven through the public chat entry point.
	CapabilityReasonInspectOnlyKind CapabilityReason = "inspect_only_kind"
	// CapabilityReasonAwaitingApproval means the chat has an unresolved approval.
	CapabilityReasonAwaitingApproval CapabilityReason = "awaiting_approval"
	// CapabilityReasonActiveElsewhere means another live run currently owns the chat.
	CapabilityReasonActiveElsewhere CapabilityReason = "active_elsewhere"
	// CapabilityReasonTranscriptUnavailable means no complete snapshot transcript can be loaded.
	CapabilityReasonTranscriptUnavailable CapabilityReason = "transcript_unavailable"
	// CapabilityReasonStorageUnsupported means the configured store cannot perform the action.
	CapabilityReasonStorageUnsupported CapabilityReason = "storage_unsupported"
	// CapabilityReasonUnknown means the row cannot prove action eligibility.
	CapabilityReasonUnknown CapabilityReason = "unknown"
)

const (
	// DefaultSessionInventoryPageSize applies when the caller omits page_size.
	DefaultSessionInventoryPageSize = 50
	// MaxSessionInventoryPageSize is the hard response-row bound.
	MaxSessionInventoryPageSize = 100
)

// ListSessionsPageRequest asks for one bounded inventory page.
type ListSessionsPageRequest struct {
	PageSize int
	Cursor   string
}

// ListSessionsPage is one bounded owner-filtered inventory response.
type ListSessionsPage struct {
	Sessions   []SessionSummary
	NextCursor string
	TotalCount int
}

type inventoryCursor struct {
	ModifiedAtUnixNano int64  `json:"m"`
	SessionID          string `json:"i"`
	Generation         string `json:"g"`
	Scope              string `json:"s"`
	Continuation       string `json:"c"`
}

func encodeInventoryCursor(cursor *port.SessionMetadataCursor) (string, error) {
	if cursor == nil {
		return "", nil
	}
	data, err := json.Marshal(inventoryCursor{
		ModifiedAtUnixNano: cursor.ModifiedAt.UnixNano(), SessionID: string(cursor.ID),
		Generation: cursor.Generation, Scope: cursor.Scope, Continuation: cursor.Continuation,
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func decodeInventoryCursor(token string) (*port.SessionMetadataCursor, error) {
	if token == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid session inventory cursor", ErrInvalidArgument)
	}
	var cursor inventoryCursor
	if err := json.Unmarshal(data, &cursor); err != nil || cursor.SessionID == "" || cursor.Generation == "" || cursor.Scope == "" || cursor.Continuation == "" {
		return nil, fmt.Errorf("%w: invalid session inventory cursor", ErrInvalidArgument)
	}
	return &port.SessionMetadataCursor{
		ModifiedAt: time.Unix(0, cursor.ModifiedAtUnixNano), ID: session.SessionID(cursor.SessionID),
		Generation: cursor.Generation, Scope: cursor.Scope, Continuation: cursor.Continuation,
	}, nil
}

func inventoryCapabilities(kind session.SessionKind, id session.SessionID, state session.State, live bool) (SessionInventoryCapabilities, SessionInventoryActionReasons) {
	caps := SessionInventoryCapabilities{Inspect: true, CopyID: id != ""}
	reasons := SessionInventoryActionReasons{
		PublicChat: CapabilityReasonUnknown, CopyID: CapabilityReasonUnknown,
		ViewTranscript: CapabilityReasonTranscriptUnavailable, Fork: CapabilityReasonUnknown,
		Rename: CapabilityReasonUnknown, Delete: CapabilityReasonUnknown,
	}
	if caps.CopyID {
		reasons.CopyID = ""
	}
	if kind != session.SessionKindMain || hasLegacyNonChatPrefix(id) {
		reasons.PublicChat = CapabilityReasonInspectOnlyKind
		reasons.Fork = CapabilityReasonInspectOnlyKind
		reasons.Rename = CapabilityReasonInspectOnlyKind
		reasons.Delete = CapabilityReasonInspectOnlyKind
		return caps, reasons
	}
	if state == session.StateAwaiting {
		reasons.PublicChat = CapabilityReasonAwaitingApproval
		reasons.Fork = CapabilityReasonAwaitingApproval
		reasons.Rename = CapabilityReasonAwaitingApproval
		reasons.Delete = CapabilityReasonAwaitingApproval
		return caps, reasons
	}
	if state == session.StateRunning || live {
		reasons.PublicChat = CapabilityReasonActiveElsewhere
		reasons.Fork = CapabilityReasonActiveElsewhere
		reasons.Rename = CapabilityReasonActiveElsewhere
		reasons.Delete = CapabilityReasonActiveElsewhere
		return caps, reasons
	}
	caps.PublicChat, caps.Fork, caps.Rename = true, true, true
	reasons.PublicChat, reasons.Fork, reasons.Rename = "", "", ""
	return caps, reasons
}

func validSessionRelationshipUTF8(relationship session.SessionRelationship) bool {
	return utf8.ValidString(string(relationship.ParentSessionID)) &&
		utf8.ValidString(string(relationship.CallID)) &&
		utf8.ValidString(relationship.ScheduleName) &&
		utf8.ValidString(string(relationship.OriginSessionID)) &&
		utf8.ValidString(relationship.TeamID) &&
		utf8.ValidString(relationship.MemberName) &&
		utf8.ValidString(string(relationship.DebugTargetID))
}

func validSessionIdentityMetadata(id session.SessionID, relationship session.SessionRelationship) bool {
	return id != "" && utf8.ValidString(string(id)) && validSessionRelationshipUTF8(relationship)
}

func metadataKeyAfter(row port.SessionDiscoveryMeta, cursor *port.SessionMetadataCursor) bool {
	return row.ModifiedAt.Before(cursor.ModifiedAt) ||
		(row.ModifiedAt.Equal(cursor.ModifiedAt) && row.ID > cursor.ID)
}

func validMetadataCursor(cursor *port.SessionMetadataCursor) bool {
	return cursor != nil && cursor.ID != "" && utf8.ValidString(string(cursor.ID)) &&
		cursor.Generation != "" && cursor.Scope != "" && cursor.Continuation != ""
}

func validateSessionMetadataPage(page port.SessionMetadataPage, request port.SessionMetadataPageRequest) error {
	if len(page.Sessions) > request.Limit {
		return fmt.Errorf("pager returned %d rows for limit %d", len(page.Sessions), request.Limit)
	}
	if page.TotalCount < 0 || page.TotalCount < len(page.Sessions) {
		return fmt.Errorf("pager returned invalid total count %d", page.TotalCount)
	}
	for i, row := range page.Sessions {
		if !validSessionIdentityMetadata(row.ID, row.Relationship) {
			return fmt.Errorf("pager returned invalid session identity metadata")
		}
		if request.OwnershipEnforced && (request.Owner == nil || !request.Owner.SameIdentity(row.Owner)) {
			return fmt.Errorf("pager returned a session outside the requested owner scope")
		}
		if request.Cursor != nil && !metadataKeyAfter(row, request.Cursor) {
			return fmt.Errorf("pager returned a row before its cursor")
		}
		if i > 0 && !metadataKeyAfter(row, &port.SessionMetadataCursor{
			ModifiedAt: page.Sessions[i-1].ModifiedAt,
			ID:         page.Sessions[i-1].ID,
		}) {
			return fmt.Errorf("pager returned rows out of keyset order")
		}
	}
	if page.NextCursor != nil {
		if len(page.Sessions) == 0 || !validMetadataCursor(page.NextCursor) {
			return fmt.Errorf("pager returned an invalid next cursor")
		}
		last := page.Sessions[len(page.Sessions)-1]
		if !page.NextCursor.ModifiedAt.Equal(last.ModifiedAt) || page.NextCursor.ID != last.ID {
			return fmt.Errorf("pager next cursor does not identify the final row")
		}
	}
	return nil
}

// ListSessionPage returns one bounded keyset page. The optional pager is a
// deployment capability: unsupported stores fail honestly instead of falling
// back to an unbounded response. Ownership criteria are sent to the store so
// filtering occurs before page formation and TotalCount.
func (s *Service) ListSessionPage(ctx context.Context, request ListSessionsPageRequest) (ListSessionsPage, error) {
	pager, ok := s.cfg.Store.(port.SessionMetadataPager)
	if !ok || !port.SupportsSessionMetadataPaging(s.cfg.Store) {
		return ListSessionsPage{}, port.ErrSessionMetadataPagingUnsupported
	}
	activityProjection := port.SupportsActivityProjection(s.cfg.Store)
	limit := request.PageSize
	if limit < 0 {
		return ListSessionsPage{}, fmt.Errorf("%w: page_size must be non-negative", ErrInvalidArgument)
	}
	if limit == 0 {
		limit = DefaultSessionInventoryPageSize
	}
	if limit > MaxSessionInventoryPageSize {
		limit = MaxSessionInventoryPageSize
	}
	cursor, err := decodeInventoryCursor(request.Cursor)
	if err != nil {
		return ListSessionsPage{}, err
	}
	pageRequest := port.SessionMetadataPageRequest{
		Limit: limit, Cursor: cursor, OwnershipEnforced: s.cfg.OwnershipEnforced,
		Owner: session.PrincipalFromContext(ctx),
	}
	page, err := pager.PageSessionMetadata(ctx, pageRequest)
	if err != nil {
		if errors.Is(err, port.ErrSessionMetadataPagingUnsupported) || errors.Is(err, port.ErrSessionMetadataCursorRestart) {
			return ListSessionsPage{}, err
		}
		return ListSessionsPage{}, fmt.Errorf("%w: list session page: %v", ErrInternal, err)
	}
	if err := validateSessionMetadataPage(page, pageRequest); err != nil {
		return ListSessionsPage{}, fmt.Errorf("%w: invalid session metadata page: %v", ErrInternal, err)
	}
	out := ListSessionsPage{Sessions: make([]SessionSummary, 0, len(page.Sessions)), TotalCount: page.TotalCount}
	for _, meta := range page.Sessions {
		if !activityProjection {
			meta.Activity = session.ActivityUnknown
		}
		out.Sessions = append(out.Sessions, s.summaryFromDiscoveryMeta(meta))
	}
	out.NextCursor, err = encodeInventoryCursor(page.NextCursor)
	if err != nil {
		return ListSessionsPage{}, fmt.Errorf("%w: encode session inventory cursor: %v", ErrInternal, err)
	}
	return out, nil
}

func sessionDeleteSupported(store port.SessionStore) bool {
	if _, ok := store.(port.PrunableStore); !ok {
		return false
	}
	if support, ok := store.(port.SessionDeleteSupport); ok {
		return support.SupportsSessionDelete()
	}
	return true
}

func (s *Service) summaryFromDiscoveryMeta(meta port.SessionDiscoveryMeta) SessionSummary {
	created := int64(0)
	if !meta.CreatedAt.IsZero() {
		created = meta.CreatedAt.Unix()
	}
	kind := meta.Kind
	if kind == "" {
		kind = session.SessionKindUnknown
	}
	caps, reasons := inventoryCapabilities(kind, meta.ID, meta.State, s.IsLive(meta.ID))
	caps.AuthoritativeTranscript = meta.State != ""
	caps.ViewTranscript = caps.AuthoritativeTranscript
	if caps.ViewTranscript {
		reasons.ViewTranscript = ""
	}
	deletableStore := sessionDeleteSupported(s.cfg.Store)
	caps.Delete = caps.Rename && deletableStore
	if caps.Delete {
		reasons.Delete = ""
	} else if caps.Rename && !deletableStore {
		reasons.Delete = CapabilityReasonStorageUnsupported
	}
	caps.ActivityReplay = s.cfg.EventLog != nil
	appliedEffort, requestedEffort := s.summaryReasoningEffort(meta.ProviderID, meta.ModelID, meta.ReasoningEffort)
	return SessionSummary{
		SessionID: string(meta.ID), ModifiedAtUnix: meta.ModifiedAt.Unix(), State: string(meta.State),
		Turns: meta.Turns, ProviderID: meta.ProviderID, ModelID: meta.ModelID,
		ReasoningEffort: appliedEffort, RequestedReasoningEffort: requestedEffort,
		CreatedAtUnix: created, Title: meta.Title,
		TitleProvenance: meta.TitleProvenance,
		Owner:           meta.Owner.Clone(), Kind: kind, Relationship: meta.Relationship,
		Activity:     meta.Activity,
		Capabilities: caps, Reasons: reasons, ReasonCode: reasons.PublicChat,
	}
}

func (s *Service) summaryReasoningEffort(providerID, modelID, persisted string) (applied, requested string) {
	persisted = strings.TrimSpace(persisted)
	if persisted == "" {
		return "", ""
	}
	if persisted == reasoningEffortAuto {
		return reasoningEffortAuto, ""
	}
	if s.cfg.AppliedReasoningEffort == nil {
		return persisted, ""
	}
	app := strings.TrimSpace(s.cfg.AppliedReasoningEffort(providerID, modelID, persisted))
	if app == "" {
		return reasoningEffortAuto, persisted
	}
	if app != persisted {
		return app, persisted
	}
	return app, ""
}

func (s *Service) summaryFromMeta(meta port.SessionMeta) SessionSummary {
	return s.summaryFromDiscoveryMeta(port.SessionDiscoveryMeta{
		ID: meta.ID, ModifiedAt: meta.ModifiedAt, State: meta.State, Turns: meta.Turns,
		ModelID: meta.ModelID, CreatedAt: meta.CreatedAt, Title: meta.Title, Owner: meta.Owner,
	})
}

// StreamSessionEvents replays a session's durable event log as a lazy iterator
// over the recorded events. It is the
// service-layer surface over port.EventLog.Read that the gRPC/HTTP handlers
// stream to a client opening an existing session (issue #245).
//
// A nil EventLog (no durable log configured) returns ErrNoEventLog so the wire
// adapters map to UNIMPLEMENTED (HTTP 501) — honestly reporting the surface is
// absent rather than pretending an unknown id. An unknown/pruned session id
// yields an EMPTY iterator (absence is data): port.EventLog.Read is defined to
// return an empty stream for an unknown id, so the service surfaces that
// verbatim. The loop stays storage-agnostic — this method never starts a run or
// makes a model call. Read-only.
//
// The returned iterator yields the events the relay PERSISTED — including the
// three log-only kinds (EvApproval/EvCompactionArchive/EvUserPrompt) a LIVE
// Converse relay skips on the client wire. The caller (the gRPC/HTTP handler)
// relays ALL of them: a client opening a PAST session wants the verdicts and
// user prompts, as they ARE the transcript. They are already metadata-only /
// redacted by construction (gauntlet #7: no raw args/deny-reason bodies/child
// content ever cross), so no extra filter applies at this layer.
func (s *Service) StreamSessionEvents(ctx context.Context, id session.SessionID) (iter.Seq2[session.Event, error], error) {
	if s.cfg.EventLog == nil {
		return nil, ErrNoEventLog
	}
	if s.cfg.OwnershipEnforced {
		if _, err := s.GetSession(ctx, id); err != nil {
			return nil, err
		}
	}
	return s.cfg.EventLog.Read(ctx, id), nil
}

// ListSessions returns the stored-session inventory — the picker metadata a
// client renders to let an operator open an EXISTING session by id (issue #245).
// It is backed by port.PrunableStore.List (type-asserted on the
// configured store); a store that does not implement PrunableStore, or one that
// returns ErrPruneUnsupported, degrades to an EMPTY slice — never an error — so
// a no-persistence/cloud server honestly reports "no sessions".
//
// Each row carries only picker metadata (id, timestamps, state, turn count,
// model id); NO conversation content is loaded. For each PrunableStore row the
// service best-effort loads the snapshot to populate State/Turns/CreatedAtUnix
// and ModelID from the session's own PERSISTED sess.ModelID (NOT
// Service.ResolvedModel, which falls back to the shared default engine's model
// for a non-live session — that would misreport every session that was ever run
// on a non-default model); a Load failure leaves those fields zeroed but still
// returns the row (a corrupt snapshot file is surfaced in the picker with its
// id/mtime, so the operator can see it exists even if it can't be opened). Rows
// are sorted most-recently-active first (modified_at descending). Read-only.
//
// Cost: each row does a Store.Load (jsonlstore: reads the last snapshot line).
// Acceptable for a picker; there is no pagination.
//
// FAST PATH: when the store implements port.MetaLister (jsonlstore does),
// ListSessions uses MetaList — a CHEAP last-line read that skips the full
// conversation — instead of a full Load per row. This keeps listing N sessions
// O(N × last-line-read) rather than O(N × filesize) for large histories. The
// MetaLister path is the same latest-line-wins source Load trusts; a store that
// does NOT implement MetaLister falls back to the Load-per-row path (correct,
// just slower; memstore/redisstore/grpcdriver use it until they implement
// MetaList). The Title from MetaList is the snapshot Title ONLY — the lazy
// deriveTitle fallback (walking the conversation) is NOT available on the fast
// path; a session whose Title was never seeded shows "" on the fast path. That
// is acceptable for a picker (the snapshot Title is seeded by the loop on the
// first genuine prompt, so the common case is populated).
func (s *Service) ListSessions(ctx context.Context) ([]SessionSummary, error) {
	// FAST PATH: a store that implements MetaLister enumerates picker metadata
	// cheaply (last-line read, no conversation unmarshal).
	if ml, ok := s.cfg.Store.(port.MetaLister); ok {
		return s.listSessionsMeta(ctx, ml)
	}
	ps, ok := s.cfg.Store.(port.PrunableStore)
	if !ok {
		return nil, nil
	}
	rows, err := ps.List(ctx)
	if err != nil {
		if errors.Is(err, port.ErrPruneUnsupported) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: list sessions: %v", ErrInternal, err)
	}
	out := make([]SessionSummary, 0, len(rows))
	for _, r := range rows {
		if s.cfg.OwnershipEnforced {
			sess, lerr := s.cfg.Store.Load(ctx, r.ID)
			if lerr != nil || !s.ownsResource(ctx, sess.Owner) {
				continue
			}
		}
		kind := session.SessionKindUnknown
		caps, reasons := inventoryCapabilities(kind, r.ID, "", s.IsLive(r.ID))
		summary := SessionSummary{
			SessionID: string(r.ID), ModifiedAtUnix: r.ModifiedAt.Unix(),
			Kind: kind, Capabilities: caps, Reasons: reasons, ReasonCode: reasons.PublicChat,
		}
		if sess, lerr := s.cfg.Store.Load(ctx, r.ID); lerr == nil && sess != nil {
			if !s.ownsResource(ctx, sess.Owner) {
				continue
			}
			summary.State = string(sess.State)
			summary.Turns = sess.Counters.Turns
			summary.CreatedAtUnix = sess.CreatedAt.Unix()
			summary.ProviderID = sess.ProviderID
			if sess.ModelID != "" {
				summary.ModelID = sess.ModelID
			}
			summary.ReasoningEffort, summary.RequestedReasoningEffort = s.summaryReasoningEffort(sess.ProviderID, sess.ModelID, sess.ReasoningEffort)
			summary.Title = DeriveTitle(sess)
			summary.TitleProvenance = sess.TitleProvenance
			summary.TitleMetadata = titlePayload(sess)
			summary.TokenUsage = sess.TokenUsageSnapshot()
			summary.Placement = sess.Placement
			// Clone: the row must not carry a live pointer into the loaded
			// session, or a consumer of the row can rewrite the recorded owner.
			summary.Owner = sess.Owner.Clone()
			summary.Kind = sess.Kind
			if summary.Kind == "" {
				summary.Kind = session.SessionKindUnknown
			}
			summary.Relationship = sess.Relationship
			summary.Capabilities, summary.Reasons = inventoryCapabilities(summary.Kind, sess.ID, sess.State, s.IsLive(sess.ID))
			summary.ReasonCode = summary.Reasons.PublicChat
			summary.Capabilities.AuthoritativeTranscript = true
			summary.Capabilities.ViewTranscript = true
			summary.Reasons.ViewTranscript = ""
			deletableStore := sessionDeleteSupported(s.cfg.Store)
			summary.Capabilities.Delete = summary.Capabilities.Rename && deletableStore
			if summary.Capabilities.Delete {
				summary.Reasons.Delete = ""
			} else if summary.Capabilities.Rename && !deletableStore {
				summary.Reasons.Delete = CapabilityReasonStorageUnsupported
			}
			summary.Capabilities.ActivityReplay = s.cfg.EventLog != nil
		}
		out = append(out, summary)
	}
	// Most-recently-active first (modified_at descending). Stable on ties so the
	// store's own ordering is preserved within an equal-mtime batch.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].ModifiedAtUnix > out[j].ModifiedAtUnix
	})
	return out, nil
}

// listSessionsMeta builds the SessionSummary slice from a MetaLister's cheap
// metadata projection (no conversation unmarshal). It is the fast-path
// implementation of ListSessions for stores that implement port.MetaLister.
func (s *Service) listSessionsMeta(ctx context.Context, ml port.MetaLister) ([]SessionSummary, error) {
	rows, err := ml.MetaList(ctx)
	if err != nil {
		if errors.Is(err, port.ErrPruneUnsupported) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: list sessions: %v", ErrInternal, err)
	}
	out := make([]SessionSummary, 0, len(rows))
	for _, r := range rows {
		if s.cfg.OwnershipEnforced {
			sess, lerr := s.cfg.Store.Load(ctx, r.ID)
			if lerr != nil || !s.ownsResource(ctx, sess.Owner) {
				continue
			}
		}
		summary := s.summaryFromMeta(r)
		// A zero CreatedAt (a snapshot with no created_at, or a corrupt row that
		// left CreatedAt at the zero time) maps to 0, NOT the zero time's Unix
		// value (-62135596800) — matching the Load-fails zeroed-fields behaviour.
		if r.CreatedAt.IsZero() {
			summary.CreatedAtUnix = 0
		}
		out = append(out, summary)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].ModifiedAtUnix > out[j].ModifiedAtUnix
	})
	return out, nil
}

// DeriveTitle returns the session's human-readable label: the snapshot Title if
// set, else the clamped text of the FIRST genuine user prompt found by walking
// sess.Conversation.Messages (via session.IsGenuineUserPrompt, which skips
// synthesised compaction summaries), else "" (no genuine prompt). It is the lazy
// display-time fallback for a session whose Title was never seeded (e.g. a
// session created before the Title field existed, or one whose first prompt
// was multimodal-only). It does NOT mutate sess.Title — NO write-on-read: the
// snapshot stays the authoritative set-once label, and the derived value is a
// pure read projection the caller places on the wire. Used by ListSessions
// (picker) and the GetSession handlers.
func DeriveTitle(sess *session.Session) string {
	if sess == nil {
		return ""
	}
	if sess.Title != "" {
		return sess.Title
	}
	if sess.Conversation == nil {
		return ""
	}
	for _, m := range sess.Conversation.Messages {
		if session.IsGenuineUserPrompt(m) && strings.TrimSpace(m.Text) != "" {
			return session.ClampTitle(m.Text)
		}
	}
	return ""
}
