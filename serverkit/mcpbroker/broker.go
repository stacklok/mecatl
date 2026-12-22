// Package mcpbroker defines the consumer-facing boundary to an MCP broker.
// Implementations may be in-process or remote; storage and transport details do
// not cross this boundary.
package mcpbroker

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"time"

	"github.com/stacklok/mecatl/contracts/sessionaffinity"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

var (
	// ErrStateUnavailable means the logical broker session or its transaction
	// state cannot be recovered. Callers should resolve a parked authorization
	// deterministically rather than silently creating a replacement transaction.
	ErrStateUnavailable = errors.New("mcp broker state unavailable")
	// ErrContinuityUnavailable means a continuity operation could not safely
	// proceed. It intentionally reveals no custody or provisional-state detail.
	ErrContinuityUnavailable = errors.New("mcp broker continuity unavailable")
	// ErrAttachmentClosed means an operation used a locally closed attachment.
	ErrAttachmentClosed = errors.New("mcp broker attachment closed")
	// ErrAuthorizationNotFound means the exact authorization reference is unknown
	// to the attached logical session.
	ErrAuthorizationNotFound = errors.New("mcp broker authorization not found")
	// ErrInvalidWorkspaceCatalogue means a broker catalogue could not be frozen
	// into a safe, internally consistent snapshot.
	ErrInvalidWorkspaceCatalogue = errors.New("mcp broker invalid workspace catalogue")
	// ErrInvalidScheduledRunCatalogue means a scheduled run's listing gave
	// tools that are not a safe, internally consistent catalogue.
	ErrInvalidScheduledRunCatalogue = errors.New("mcp broker invalid scheduled run catalogue")
	// ErrScheduledRunLapsed means a scheduled run found that something its
	// schedule's owner set up has lapsed since setup, such as a provider
	// connection, so the run ends as needing owner action: a gateway server
	// listed no tools or only its sign-in tool, or a listing or call was
	// refused with subject_unknown or consent_required, or answered with
	// connection_required. Nobody is present to fix it during the run.
	ErrScheduledRunLapsed = errors.New("mcp broker scheduled run lapsed")
)

// ScheduledRunLapse is the error of a lapse a scheduled run found: it names
// the gateway server that lapsed, and wraps ErrScheduledRunLapsed with the
// cause, so the run's owner and the broker's audit trail learn which server
// to reconnect.
type ScheduledRunLapse struct {
	// Server is the gateway server that lapsed.
	Server string
	// Err describes the lapse; it wraps ErrScheduledRunLapsed.
	Err error
}

func (e *ScheduledRunLapse) Error() string { return e.Err.Error() }

func (e *ScheduledRunLapse) Unwrap() error { return e.Err }

// LapsedServer returns the gateway server err names as lapsed, and whether
// err is a ScheduledRunLapse that names one.
func LapsedServer(err error) (string, bool) {
	var lapse *ScheduledRunLapse
	if !errors.As(err, &lapse) || lapse.Server == "" {
		return "", false
	}
	return lapse.Server, true
}

// MaxLogicalSessionIDBytes bounds logical session identifiers before registry access.
const MaxLogicalSessionIDBytes = sessionaffinity.MaxValueBytes

// ValidLogicalSessionID is the shared bounded identifier contract. It matches the
// session-affinity header rule so an admitted session can also be reached
// through the Converse client and connector inventory.
func ValidLogicalSessionID(id session.SessionID) bool {
	return sessionaffinity.ValidValue(string(id))
}

// AttachOutcome is the closed result vocabulary for AttachSession.
type AttachOutcome string

const (
	// AttachCreated means the logical broker session was created.
	AttachCreated AttachOutcome = "created"
	// AttachReattached means a session handle was opened to existing logical state.
	AttachReattached AttachOutcome = "reattached"
)

// CloseOutcome is the closed, idempotent result vocabulary for Attachment.Close.
type CloseOutcome string

const (
	// CloseClosed means this call released the local session handle.
	CloseClosed CloseOutcome = "closed"
	// CloseAlreadyClosed means the session handle had already been released.
	CloseAlreadyClosed CloseOutcome = "already_closed"
)

// DeleteOutcome is the closed, idempotent result vocabulary for DeleteSession.
type DeleteOutcome string

const (
	// DeleteDeleted means logical broker state existed and was deleted.
	DeleteDeleted DeleteOutcome = "deleted"
	// DeleteNotFound means no logical broker state existed; the requested end
	// state is already satisfied.
	DeleteNotFound DeleteOutcome = "not_found"
)

// CancelOutcome is the closed, idempotent result vocabulary for cancellation.
type CancelOutcome string

const (
	// CancelCancelled means this call cancelled the pending authorization.
	CancelCancelled CancelOutcome = "cancelled"
	// CancelAlreadyCancelled means that exact authorization was already cancelled.
	CancelAlreadyCancelled CancelOutcome = "already_cancelled"
	// CancelAlreadyResolved means that exact authorization had another terminal
	// status. AuthorizationStatus reports which one.
	CancelAlreadyResolved CancelOutcome = "already_resolved"
)

// WorkspaceEnrollmentStatus is the closed broker-authored state of one
// pre-prompt workspace enrollment.
type WorkspaceEnrollmentStatus string

// Workspace enrollment statuses.
const (
	WorkspaceEnrollmentPending   WorkspaceEnrollmentStatus = "pending"
	WorkspaceEnrollmentConnected WorkspaceEnrollmentStatus = "connected"
	WorkspaceEnrollmentDenied    WorkspaceEnrollmentStatus = "denied"
	WorkspaceEnrollmentCancelled WorkspaceEnrollmentStatus = "cancelled"
	WorkspaceEnrollmentExpired   WorkspaceEnrollmentStatus = "expired"
	WorkspaceEnrollmentFailed    WorkspaceEnrollmentStatus = "failed"
)

// Valid reports whether s is a defined workspace-enrollment status.
func (s WorkspaceEnrollmentStatus) Valid() bool {
	switch s {
	case WorkspaceEnrollmentPending, WorkspaceEnrollmentConnected,
		WorkspaceEnrollmentDenied, WorkspaceEnrollmentCancelled,
		WorkspaceEnrollmentExpired, WorkspaceEnrollmentFailed:
		return true
	default:
		return false
	}
}

// WorkspaceEnrollmentRef is the durable, presentation-safe correlation for one
// broker-owned enrollment. It contains no URL, credential, backend selection, or
// discovered definition.
type WorkspaceEnrollmentRef struct {
	// ID identifies the enrollment transaction without exposing its process-local state.
	ID session.WorkspaceEnrollmentID
	// RequiredServices records how many broker services must be connected before the
	// enrollment may publish a complete catalogue.
	RequiredServices uint32
	// ExpiresAt is the broker's absolute expiry for this enrollment reference.
	ExpiresAt time.Time
}

// Valid reports whether r is a complete enrollment reference.
func (r WorkspaceEnrollmentRef) Valid() bool {
	return r.ID.Valid() && r.RequiredServices > 0 && !r.ExpiresAt.IsZero()
}

// WorkspaceEnrollmentPresentation is the ephemeral browser presentation for an
// enrollment. URL deliberately exists only on this non-durable value.
type WorkspaceEnrollmentPresentation struct {
	// Ref is the exact enrollment transaction the browser flow must complete.
	Ref WorkspaceEnrollmentRef
	// URL is a short-lived presentation address; callers must not persist it as authority.
	URL string
	// ObserveNow reports that the bundle may complete without the browser: the
	// caller observes it at once and presents URL only while it stays pending.
	ObserveNow bool
}

// Valid reports whether p has a valid reference and an absolute HTTP(S) URL.
func (p WorkspaceEnrollmentPresentation) Valid() bool {
	parsed, err := url.ParseRequestURI(p.URL)
	return p.Ref.Valid() && err == nil && parsed.Host != "" &&
		(parsed.Scheme == "https" || parsed.Scheme == "http")
}

// WorkspaceCatalogue is an immutable snapshot of the complete frozen tool
// catalogue proven by one exact enrollment. Construct it with
// NewWorkspaceCatalogue; its accessors return defensive copies. The private
// marker seals construction to this package.
type WorkspaceCatalogue interface {
	Valid() bool
	Ref() WorkspaceEnrollmentRef
	Tools() []tool.Tool
	ToolNames() []string
	workspaceCatalogue()
}

type workspaceCatalogue struct {
	ref       WorkspaceEnrollmentRef
	tools     []tool.Tool
	toolNames []string
}

// NewWorkspaceCatalogue snapshots each tool's specification exactly once and
// returns executable wrappers whose Spec method serves that frozen value,
// with their names, a valid exact authority tool-name set.
func NewWorkspaceCatalogue(ref WorkspaceEnrollmentRef, tools []tool.Tool) (WorkspaceCatalogue, error) {
	if !ref.Valid() {
		return nil, ErrInvalidWorkspaceCatalogue
	}
	specs, names, err := catalogueSpecs(tools, ErrInvalidWorkspaceCatalogue)
	if err != nil {
		return nil, err
	}
	frozen := make([]tool.Tool, 0, len(tools))
	for i, candidate := range tools {
		spec := specs[i]
		_, serial := candidate.(tool.DispatchSerial)
		if requester, ok := candidate.(tool.AuthorizationRequester); ok {
			base := frozenAuthorizationTool{AuthorizationRequester: requester, spec: spec}
			if serial {
				frozen = append(frozen, &frozenAuthorizationSerialTool{frozenAuthorizationTool: base})
			} else {
				frozen = append(frozen, &base)
			}
		} else {
			base := frozenTool{Tool: candidate, spec: spec}
			if serial {
				frozen = append(frozen, &frozenSerialTool{frozenTool: base})
			} else {
				frozen = append(frozen, &base)
			}
		}
	}
	return &workspaceCatalogue{ref: ref, tools: frozen, toolNames: names}, nil
}

// catalogueSpecs snapshots each tool's specification exactly once and
// returns the snapshots with their names, a valid exact authority tool-name
// set. A nil or PlanOnly tool, or names that are not such a set, are
// refused with invalid, the calling catalogue's error.
func catalogueSpecs(tools []tool.Tool, invalid error) ([]tool.ToolSpec, []string, error) {
	specs := make([]tool.ToolSpec, 0, len(tools))
	names := make([]string, 0, len(tools))
	for _, candidate := range tools {
		if nilTool(candidate) {
			return nil, nil, invalid
		}
		if _, planOnly := candidate.(tool.PlanOnly); planOnly {
			// PlanOnly is a composition-registered, model-visibility marker with
			// no MCP-protocol equivalent; it cannot legitimately arrive via
			// discovery. Refuse loudly rather than silently drop the marker.
			return nil, nil, invalid
		}
		spec := cloneToolSpec(candidate.Spec())
		if !session.ValidWorkspaceEnrollmentToolNames(append(names, spec.Name)) {
			return nil, nil, invalid
		}
		specs = append(specs, spec)
		names = append(names, spec.Name)
	}
	return specs, names, nil
}

func (*workspaceCatalogue) workspaceCatalogue() {}

// Valid reports whether c was created by NewWorkspaceCatalogue.
func (*workspaceCatalogue) Valid() bool { return true }

// Ref returns the exact enrollment correlation proven by this catalogue.
func (c *workspaceCatalogue) Ref() WorkspaceEnrollmentRef { return c.ref }

// Tools returns a copied slice of executable tools bound to frozen specs.
func (c *workspaceCatalogue) Tools() []tool.Tool {
	return append([]tool.Tool(nil), c.tools...)
}

// ToolNames returns the copied exact authority tool-name set derived from the
// same frozen specs served by Tools.
func (c *workspaceCatalogue) ToolNames() []string {
	return append([]string(nil), c.toolNames...)
}

type frozenTool struct {
	tool.Tool
	spec tool.ToolSpec
}

func (t *frozenTool) Spec() tool.ToolSpec { return cloneToolSpec(t.spec) }

// Advertised forwards to the wrapped tool's own Disclosable projection when it
// has one, so the freeze boundary does not silently widen what the model sees
// (Catalog.AdvertisedSpecs falls back to Spec() for a non-Disclosable tool,
// which the frozen spec already serves correctly).
func (t *frozenTool) Advertised() tool.ToolSpec {
	if d, ok := t.Tool.(tool.Disclosable); ok {
		return d.Advertised()
	}
	return cloneToolSpec(t.spec)
}

// HelperGatewayTool forwards to the wrapped tool, so the freeze boundary does
// not hide a gateway route from the helpers and named-definition agents that
// call it with their own credential; a wrapped tool that is no gateway route
// offers none.
func (t *frozenTool) HelperGatewayTool() (tool.Tool, bool) {
	if g, ok := t.Tool.(interface{ HelperGatewayTool() (tool.Tool, bool) }); ok {
		return g.HelperGatewayTool()
	}
	return nil, false
}

// GatewayServer forwards to the wrapped tool: the backend its calls are routed
// to, or "", which no definition's limit grants, when it names none.
func (t *frozenTool) GatewayServer() string {
	if g, ok := t.Tool.(interface{ GatewayServer() string }); ok {
		return g.GatewayServer()
	}
	return ""
}

type frozenAuthorizationTool struct {
	tool.AuthorizationRequester
	spec tool.ToolSpec
}

func (t *frozenAuthorizationTool) Spec() tool.ToolSpec { return cloneToolSpec(t.spec) }

func (t *frozenAuthorizationTool) Advertised() tool.ToolSpec {
	if d, ok := t.AuthorizationRequester.(tool.Disclosable); ok {
		return d.Advertised()
	}
	return cloneToolSpec(t.spec)
}

// frozenSerialTool/frozenAuthorizationSerialTool preserve the tool.DispatchSerial
// marker through the freeze boundary for a source that implements it. Wrapping
// unconditionally would serialize every broker tool; NewWorkspaceCatalogue
// selects the *Serial variant only when the source implements the marker.
type frozenSerialTool struct{ frozenTool }

func (*frozenSerialTool) DispatchSerialTool() {}

type frozenAuthorizationSerialTool struct{ frozenAuthorizationTool }

func (*frozenAuthorizationSerialTool) DispatchSerialTool() {}

func cloneToolSpec(spec tool.ToolSpec) tool.ToolSpec {
	spec.Schema = append([]byte(nil), spec.Schema...)
	return spec
}

func nilTool(candidate tool.Tool) bool {
	if candidate == nil {
		return true
	}
	value := reflect.ValueOf(candidate)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

// WorkspaceEnrollmentResult is a broker-authored observation. A connected
// result proves one complete frozen catalogue; every other state forbids one.
type WorkspaceEnrollmentResult struct {
	Ref       WorkspaceEnrollmentRef
	Status    WorkspaceEnrollmentStatus
	Catalogue WorkspaceCatalogue
}

// Valid reports whether r is internally consistent and fail-closed.
func (r WorkspaceEnrollmentResult) Valid() bool {
	if !r.Ref.Valid() || !r.Status.Valid() {
		return false
	}
	if r.Status != WorkspaceEnrollmentConnected {
		return r.Catalogue == nil
	}
	return r.Catalogue != nil && r.Catalogue.Ref() == r.Ref && r.Catalogue.Valid()
}

// WorkspaceEnrollmentAttachment is the enrollment capability every Attachment
// provides. Callers may begin, observe, cancel, or explicitly reset broker-
// owned state, but can never submit status, discovered definitions, authority,
// or success.
type WorkspaceEnrollmentAttachment interface {
	ResetWorkspaceEnrollment(context.Context) error
	// BeginWorkspaceEnrollment creates a broker-owned enrollment and returns a
	// short-lived browser presentation for it.
	BeginWorkspaceEnrollment(context.Context) (WorkspaceEnrollmentPresentation, error)
	// ObserveWorkspaceEnrollment returns the broker's current result for this exact ref.
	ObserveWorkspaceEnrollment(context.Context, WorkspaceEnrollmentRef) (WorkspaceEnrollmentResult, error)
	// CancelWorkspaceEnrollment settles this exact enrollment as cancelled when possible.
	CancelWorkspaceEnrollment(context.Context, WorkspaceEnrollmentRef) (WorkspaceEnrollmentResult, error)
}

// CompletedEnrollmentAttachment is implemented by an Attachment that can report
// the completed workspace enrollment its logical session holds. An attachment
// opened for a session whose enrollment completed is already carrying that
// frozen catalogue, so the host can rebuild the session's engine over it
// without enrolling again. Attachments of a broker that cannot report it do
// not implement the interface, and the host restores nothing.
type CompletedEnrollmentAttachment interface {
	// CompletedWorkspaceCatalogue returns the frozen catalogue of the logical
	// session's completed enrollment, or false when none is installed on this
	// attachment: never completed, reset, or the handle is closed.
	CompletedWorkspaceCatalogue() (WorkspaceCatalogue, bool)
}

// Service attaches consumers to broker state keyed by the stable mecatl session
// identity. AttachSession does not transfer ownership: multiple process-local
// session handles may refer to the same logical state. DeleteSession, unlike Close,
// durably and idempotently destroys that logical state.
type Service interface {
	// AttachSession opens a local session handle to the current incarnation,
	// creating logical state when necessary.
	AttachSession(context.Context, session.SessionID) (Attachment, AttachOutcome, error)
	// DeleteSession durably invalidates every session handle to the deleted logical
	// session incarnation. A later AttachSession with the same SessionID creates a
	// new incarnation; stale session handles must return ErrStateUnavailable. Any
	// generation or fencing mechanism used to enforce this remains private.
	DeleteSession(context.Context, session.SessionID) (DeleteOutcome, error)
}

// Attachment is a process-local handle to one logical broker session.
//
// Authorization operations take session.ExternalAuthorization so callers reuse
// the aggregate's existing value instead of a second broker DTO. Identity is the
// stable authorization ID plus opaque AuthorizationBinding; ExpiresAt is freshness
// metadata and must not participate in lookup equality. Implementations must not
// infer a transaction from only the session or authorization ID.
type Attachment interface {
	WorkspaceEnrollmentAttachment
	// Commit publishes a newly created logical session after its host session is
	// durable. It is idempotent. On a reattached handle it is a no-op. The
	// implementation keeps any creation token private so remote brokers can provide
	// the same transaction without exposing storage generations or CAS values.
	Commit(context.Context) error
	// Abort abandons this session handle's uncommitted creation and closes the local
	// handle. It may delete logical state only while that creation is still private;
	// once another session handle has observed the session, Abort must preserve that
	// peer and degrade to local close. It is idempotent.
	Abort(context.Context) error
	// Binding is the opaque identity of this exact logical-session incarnation.
	// It is persisted by the host and must match exactly on reattachment.
	Binding() session.ExternalBinding
	// Tools returns independently owned wrappers bound to this session handle.
	Tools() []tool.Tool
	// CallMcpWithQueryTool returns the CallMcpWithQuery wrapper bound to this
	// session handle, or nil when the handle has no eligible routes. Tools does not
	// include it; a host building a catalogue from Tools adds it separately.
	CallMcpWithQueryTool() tool.Tool
	// PrepareGrantedAuthorization publishes the catalogue for the exact granted
	// authorization of a parked call and returns the tools the host rebuilds the
	// parked session from, with the broker's verdict on the parked arguments. A
	// non-nil GrantedAuthorization.ArgumentsErr means the host must not execute
	// the parked call.
	PrepareGrantedAuthorization(context.Context, session.PendingAuthorization) (GrantedAuthorization, error)
	// PresentAuthorization returns the live presentation URL for the exact
	// authorization. The URL is deliberately an ephemeral return value: it is not
	// part of ExternalAuthorization or any broker reference intended for storage.
	// PresentPendingAuthorization composes it with a pending check.
	PresentAuthorization(context.Context, session.ExternalAuthorization) (string, error)
	// AuthorizationStatus queries the exact authorization and remains available
	// after closing an old session handle and reattaching to the logical session.
	AuthorizationStatus(context.Context, session.ExternalAuthorization) (session.AuthorizationStatus, error)
	// CancelAuthorization precisely cancels the exact authorization reference.
	// SettleAuthorization and ExpireAuthorization reconcile its outcome into a
	// terminal status.
	CancelAuthorization(context.Context, session.ExternalAuthorization) (CancelOutcome, error)
	// Close releases only this local session handle and is idempotent. It never
	// deletes logical broker state.
	Close(context.Context) (CloseOutcome, error)
}
