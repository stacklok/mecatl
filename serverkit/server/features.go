package server

// APIMajor is the wire-contract major version this build speaks.
//
// It starts at 1 and bumps ONLY on a genuine break. Every additive change —
// a new RPC, a new field, a new capability — is announced through the feature
// vocabulary below instead, which is the entire reason that vocabulary exists.
// A client gates on APIMajor plus feature identifiers and NEVER on a
// server/package semver comparison: mecatl is deployed from main as often as
// from a tag, and a version string cannot tell a client whether a given RPC
// exists.
const APIMajor int32 = 2

// A feature identifier is an OPEN STRING, not an enum value.
//
// This is the discipline the event taxonomy already settled on the same axis
// (AGENTS.md: EvNoProgress/StopNoProgress are "STRING passthroughs on the wire
// … no `task generate` needed"). A closed proto enum would make every added
// feature a wire-compat event requiring codegen and a proto review, and would
// leave an older client decoding new values as UNKNOWN while its exhaustive
// switch silently grew a dead branch. Adding a server feature should be a minor
// SDK release, not a schema change.
//
// Identifiers are STABLE ONCE PUBLISHED. Renaming one is a break dressed up as
// a refactor: a deployed client gates on the exact string.
const (
	// FeatureExecutionTemplates gates the authenticated public template catalog.
	FeatureExecutionTemplates = "execution_templates"
	// FeatureExactPlanAskControl reports both strict ResolvePlanAsk transports
	// when the deployment can durably record a known continuation failure.
	FeatureExactPlanAskControl = "exact_plan_ask_control"

	// FeatureHTTPSteer is the unary HTTP steer and cancel-steer control pair
	// (issue #873). The engine-level steer capability remains a
	// separate runtime fact; this identifier reports that the HTTP transport
	// implements the routes the TypeScript SDK can drive.
	FeatureHTTPSteer = "http_steer"

	// FeatureSkillFiles is the read-only skill-file pair: the ListSkillFiles and
	// ReadSkillFile RPCs and their GET /v1/skills/files routes. Against a daemon
	// that lacks it, the routes answer a generic 404 that looks like skill_not_found,
	// so a client checks this identifier before offering a skill's files.
	FeatureSkillFiles = "skill_files"

	// FeatureServerInfo is this RPC itself. It is degenerate over the wire — a
	// client that received a response already knows the server implements it —
	// but it is load-bearing as the registry's self-test: the feature set is
	// never empty, so "empty means something went wrong" stays a usable
	// assertion for every other consumer.
	FeatureServerInfo = "server_info"

	// FeatureWatchSessionEvents is the durable replay-then-follow watch — the
	// WatchSessionEvents RPC and its SSE peer (issue #821).
	//
	// It answers "does this BUILD implement the watch?", which is the question a
	// client needs before it decides between one watch and the older
	// replay-then-subscribe dance. It deliberately does NOT answer "will a watch
	// succeed here": that additionally depends on the wired event log implementing
	// the cursor seam, which is a DEPLOYMENT fact and is reported by the
	// watch_unsupported error instead.
	//
	// The DISAMBIGUATOR is the stable `code` string, not the gRPC status.
	// watch_unsupported is registered as Unimplemented — exactly what grpc-go
	// returns for a method the server does not have — so a client switching on the
	// status alone still cannot separate a cursor-less store from version skew; it
	// has to read the code. That is the contract's design rather than a compromise:
	// the sibling no_event_log refusal ships the same status for the same class of
	// fact one level up, and moving this one to FailedPrecondition would make two
	// sibling refusals disagree while breaking clients whose Unimplemented handling
	// already covers it. What the feature flag buys is that a client never has to
	// reach the error at all to know whether the build has the RPC.
	FeatureWatchSessionEvents = "watch_session_events"

	// FeatureMCPServersOnCreate is client-provided MCP servers on session
	// creation — CreateSessionRequest.mcp_servers and its HTTP peer (issue #821).
	FeatureMCPServersOnCreate = "mcp_servers_on_create"

	// FeaturePromptFreeControls is the run-ID-addressed unary control family:
	// resolve-ask, cancel, steer, and cancel-steer.
	FeaturePromptFreeControls = "prompt_free_controls"

	// FeatureSessionActivityInventory reports that ListSessions pages carry the
	// atomically persisted activity projection.
	FeatureSessionActivityInventory = "session_activity_inventory"

	// FeatureSessionAgentDefinitions reports root agent-definition binding on both
	// create transports, independent of whether any definitions are configured.
	FeatureSessionAgentDefinitions = "session_agent_definitions"
	// FeatureSessionPermissionModes reports the five session-scoped permission
	// modes (plan, default, accept-edits, auto, yolo): AUTO and YOLO are valid on
	// CreateSession, SetMode, and session reads; each mode's authority applies
	// per session within the server ceiling; and an unspecified CreateSession
	// mode resolves to the server's configured default. The legacy posture
	// capability cannot answer this: an older server advertises auto/yolo
	// posture without supporting these session modes.
	FeatureSessionPermissionModes = "session_permission_modes"

	// FeatureRefusedModeRecovery reports that SetMode recovers a stored session
	// parked awaiting an approval in a mode this server no longer admits: a
	// SetMode to an admitted, strictly lower mode cancels the pending turn
	// without running it and applies the mode, instead of refusing mid-turn.
	// Every other SetMode on an awaiting session is still refused.
	FeatureRefusedModeRecovery = "refused_mode_recovery"

	// FeatureModelEffortLevels reports that ListModels carries each model's
	// effort_levels and effort_levels_known, and resolved_model carries
	// requested_reasoning_effort. Without it an empty effort_levels says nothing.
	FeatureModelEffortLevels = "model_effort_levels"

	// FeatureSessionModelReset reports that ForkSession honors reset_model and
	// reset_reasoning_effort, and (when session_model_switch is also advertised)
	// SetModel honors an empty model_id ("") to clear the session's explicit
	// provider/model override back to the server's configured default on the
	// session's own provider.
	FeatureSessionModelReset = "session_model_reset"

	// FeatureSessionModelSwitch reports that SetModel, on both transports, changes
	// an idle session's model and reasoning effort in place on the session's own
	// provider. It is advertised only where the deployment builds per-session
	// engines, which a switch needs. A client that does not see it forks the
	// session with ForkSession, as before; a provider change always forks.
	FeatureSessionModelSwitch = "session_model_switch"

	// FeatureTranscriptPoint reports that GetSessionTranscript, on both
	// transports, takes an audit record's incarnation and tool_call_id and
	// answers with the point it references. An older server ignores both
	// request fields and returns the whole transcript with no point, so a
	// client following a reference must require this feature.
	FeatureTranscriptPoint = "transcript_point"

	// FeatureScheduleSetup reports schedule setup on both transports: the
	// SetUpSchedule and RevokeScheduleGrant RPCs, their POST
	// /v1/schedules/{name}/setup and /revoke routes, and the setup status on
	// every Schedule read. It is advertised only where the deployment runs
	// the identity broker, stores schedules, and can issue schedule grants
	// (the broker has a hosted authorization server whose schedule grants
	// are not turned off); an older server answers the
	// routes with a generic 404 or Unimplemented.
	FeatureScheduleSetup = "schedule_setup"

	// FeatureScheduleSetupCeiling reports that every setup status, on both
	// transports, carries ceiling: the gateway servers and tools the
	// definition a schedule runs allows. It is advertised with
	// FeatureScheduleSetup; without it an empty ceiling says nothing.
	FeatureScheduleSetupCeiling = "schedule_setup_ceiling"

	// FeatureScheduleUpdatePrecondition reports that every Schedule read
	// carries version, and that UpdateSchedule honours expected_version, a
	// query parameter of PUT /v1/schedules/{name} over HTTP: it refuses an update of
	// a spec that changed since it was read with schedule_changed. An older
	// server ignores both, so a client relying on the check must require
	// this feature.
	FeatureScheduleUpdatePrecondition = "schedule_update_precondition"
)

// FeatureScope is what the DEPLOYMENT permits, as distinct from what the build
// implements. It combines composition policy and wired storage capabilities;
// neither is inferred from a request's socket state.
//
// One *Service backs both the gRPC and HTTP listeners, so each scope value is
// shared by both compatibility transports.
type FeatureScope struct {
	// ExactPlanAskControl requires durable failure recording for accepted
	// server-owned plan continuations.
	ExactPlanAskControl bool
	// ClientMCPOnCreate reports whether this deployment accepts
	// CreateSessionRequest.mcp_servers.
	ClientMCPOnCreate bool
	// SessionActivityInventory reports whether ListSessions reads an atomic,
	// activity-projecting metadata pager.
	SessionActivityInventory bool
	// ScheduleSetup reports whether this deployment runs the identity broker,
	// stores schedules and can issue schedule grants, which schedule setup
	// needs.
	ScheduleSetup bool
	// SessionModelSwitch reports whether this deployment builds per-session
	// engines, which an in-place model or effort switch needs to build the new
	// engine before it saves.
	SessionModelSwitch bool
}

// allFeatures is the registry: the single source of truth both transports read.
//
// It is deliberately a plain sorted slice rather than a set keyed off scattered
// call sites. Each PR in the #821 server-enabler stack appends its own
// identifier as it lands, so a partially-deployed stack — which WILL exist,
// because these land in main incrementally — describes itself honestly instead
// of advertising capabilities its build does not have.
//
// ORDERING: sorted, and kept sorted by the registry test. The response is a
// repeated string and a client must treat it as a set, but a stable order keeps
// diffs and golden fixtures readable.
var allFeatures = []string{
	FeatureExactPlanAskControl,
	FeatureExecutionTemplates,
	FeatureHTTPSteer,
	FeatureMCPServersOnCreate,
	FeatureModelEffortLevels,
	FeaturePromptFreeControls,
	FeatureRefusedModeRecovery,
	FeatureScheduleSetup,
	FeatureScheduleSetupCeiling,
	FeatureScheduleUpdatePrecondition,
	FeatureServerInfo,
	FeatureSessionActivityInventory,
	FeatureSessionAgentDefinitions,
	FeatureSessionModelReset,
	FeatureSessionModelSwitch,
	FeatureSessionPermissionModes,
	FeatureSkillFiles,
	FeatureTranscriptPoint,
	FeatureWatchSessionEvents,
}

// permittedBy reports whether scope permits the named feature.
//
// Only deployment-dependent identifiers appear here; everything else is a pure
// build fact and is always permitted. Keeping the filter as one switch — rather than
// each transport testing its own conditions — is what stops the two surfaces
// from advertising different sets, which is the failure the scope note in
// serverFeatures warns about.
func permittedBy(scope FeatureScope, feature string) bool {
	switch feature {
	case FeatureExactPlanAskControl:
		return scope.ExactPlanAskControl
	case FeatureMCPServersOnCreate:
		return scope.ClientMCPOnCreate
	case FeatureSessionActivityInventory:
		return scope.SessionActivityInventory
	case FeatureScheduleSetup, FeatureScheduleSetupCeiling:
		return scope.ScheduleSetup
	case FeatureSessionModelSwitch:
		return scope.SessionModelSwitch
	default:
		return true
	}
}

// serverFeatures returns the feature identifiers this build implements, as a
// fresh sorted copy.
//
// The copy is not defensive politeness: the slice reaches a proto message that
// the gRPC layer may retain, and a caller mutating the shared backing array
// would corrupt every subsequent response from the process.
//
// SCOPE: a feature that is reachable only on some
// deployments is advertised only where it is permitted, so this set reads as
// "what this build implements AND this deployment permits". The scope argument
// is how that filtering stays in ONE place: the callers hand in the composition
// policy and never do their own filtering, so the two transports cannot drift.
//
// The advertisement and the enforcement therefore read the SAME value —
// Config.ClientMCPOnCreate — which is what makes the advertisement honest: a
// deployment cannot advertise mcp_servers_on_create and then refuse the request,
// nor refuse it while staying silent about the refusal.
func serverFeatures(scope FeatureScope) []string {
	out := make([]string, 0, len(allFeatures))
	for _, f := range allFeatures {
		if permittedBy(scope, f) {
			out = append(out, f)
		}
	}
	return out
}
