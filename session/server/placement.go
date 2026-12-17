//nolint:revive // Host-only lifecycle seams are exported solely for internal adapter composition.
package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

var (
	// ErrInvalidPlacementSelection reports a malformed selector or binding request.
	ErrInvalidPlacementSelection = errors.New("server: invalid placement selection")
	// ErrPlacementNotFound deliberately covers absent and authorization-hidden selectors.
	ErrPlacementNotFound = errors.New("server: placement selector not found")
	// ErrPlacementStale reports an expired selector without disclosing hidden choices.
	ErrPlacementStale = errors.New("server: placement selector is stale")
	// ErrPlacementUnavailable reports a known, authorized placement whose backend is unavailable.
	ErrPlacementUnavailable = errors.New("server: placement unavailable")
	// ErrPlacementChanged reports an inventory revision race during Bind.
	ErrPlacementChanged = errors.New("server: placement changed during bind")
	// ErrExecutorReplacing reports a placement whose executor the provider is
	// replacing; run entries wait for it without the session's locks.
	ErrExecutorReplacing = fmt.Errorf("%w: executor is being replaced", ErrPlacementUnavailable)
	// ErrInvalidPlacementBinding reports unsafe or internally inconsistent provider output.
	ErrInvalidPlacementBinding = errors.New("server: invalid placement binding")
)

const readinessRemediation = "run 'mecated microvm doctor' and inspect the mecatui/server diagnostics log, then retry"

type placementReadinessError struct {
	stage, category, cause string
}

func (e *placementReadinessError) Error() string {
	return fmt.Sprintf("server: placement unavailable: microvm readiness failed; stage=%s; category=%s; cause=%s; remediation=%s", e.stage, e.category, e.cause, readinessRemediation)
}

func (*placementReadinessError) Unwrap() error { return ErrPlacementUnavailable }

// NewPlacementReadinessError constructs the bounded public projection of a
// placement readiness failure. Unknown values fail closed to generic placement
// unavailability rather than carrying provider text across the server boundary.
func NewPlacementReadinessError(stage, category, cause string) error {
	stages := map[string]bool{"prepare": true, "preflight": true, "download": true, "verify": true, "install": true, "daemon": true, "socket": true, "health": true, "ready": true}
	causes := map[string]string{
		"unsupported_platform":    "microvm-local requires Linux amd64 with KVM, use host-local on this host",
		"host_prerequisite":       "a required host prerequisite is unavailable, run microvm doctor for host remediation",
		"artifact_download":       "microVM artifacts could not be downloaded, check connectivity and retry",
		"artifact_verification":   "microVM artifact verification failed, do not use the downloaded artifacts",
		"artifact_install":        "verified microVM artifacts could not be installed",
		"daemon_policy_identity":  "the microVM daemon, policy, or identity check failed, inspect doctor and diagnostics before retrying",
		"readiness_configuration": "microVM readiness configuration is unavailable or invalid",
	}
	kvmCause := category == "host_prerequisite" && cause == "KVM is unavailable to the current user, run microvm doctor for host remediation"
	if !stages[stage] || (causes[category] != cause && !kvmCause) {
		return ErrPlacementUnavailable
	}
	return &placementReadinessError{stage: stage, category: category, cause: cause}
}

// PlacementScope is a trusted composition-owned authorization scope. It is not
// derived from a placement ID or filesystem path.
type PlacementScope string

// PlacementOperation identifies the server operation requesting a new binding.
type PlacementOperation string

const (
	// PlacementOperationCreate binds a placement for a new root session.
	PlacementOperationCreate PlacementOperation = "create"
	// PlacementOperationSuccessor binds or reauthorizes a placement while
	// creating a successor session.
	PlacementOperationSuccessor PlacementOperation = "successor"
)

// PlacementSelector is the private server/provider binding protocol. It never
// crosses the engine or public transport boundary.
type PlacementSelector struct {
	Kind      PlacementSelectorKind
	ID        string
	Revision  string
	Source    session.SessionID
	SourceRef session.EnvironmentRef
}

// PlacementSelectorKind is the closed private binding vocabulary.
type PlacementSelectorKind string

// Private placement selector kinds.
const (
	PlacementSelectorTemplate PlacementSelectorKind = "template"
	PlacementSelectorDefault  PlacementSelectorKind = "default"
	PlacementSelectorNoFS     PlacementSelectorKind = "no-fs"
	PlacementSelectorWorktree PlacementSelectorKind = "worktree"
)

// DefaultPlacement selects the provider-owned deployment default.
func DefaultPlacement() PlacementSelector {
	return PlacementSelector{Kind: PlacementSelectorDefault}
}

// NoFSPlacement selects explicit filesystem attenuation.
func NoFSPlacement() PlacementSelector { return PlacementSelector{Kind: PlacementSelectorNoFS} }

// SelectWorktree carries a source-scoped ephemeral selector to the provider.
func SelectWorktree(source session.SessionID, ref session.EnvironmentRef, token string) PlacementSelector {
	return PlacementSelector{Kind: PlacementSelectorWorktree, ID: token, Source: source, SourceRef: ref}
}

// SelectTemplate binds a validated operator-owned recipe by exact revision.
func SelectTemplate(id, revision string) PlacementSelector {
	return PlacementSelector{Kind: PlacementSelectorTemplate, ID: id, Revision: revision}
}

// IsTemplate reports whether an exact execution template was selected.
func (s PlacementSelector) IsTemplate() bool { return s.Kind == PlacementSelectorTemplate }

// IsDefault reports whether the deployment default was selected.
func (s PlacementSelector) IsDefault() bool { return s.Kind == PlacementSelectorDefault }

// IsNoFS reports whether filesystem attenuation was selected.
func (s PlacementSelector) IsNoFS() bool { return s.Kind == PlacementSelectorNoFS }

// IsWorktree reports whether a source-scoped worktree token was selected.
func (s PlacementSelector) IsWorktree() bool { return s.Kind == PlacementSelectorWorktree }

// Valid reports whether the selector has exactly one valid protocol shape.
//
//nolint:gocyclo // Selector validation keeps every protocol shape explicit at this boundary.
func (s PlacementSelector) Valid() bool {
	switch s.Kind {
	case PlacementSelectorDefault, PlacementSelectorNoFS:
		return s.ID == "" && s.Revision == "" && s.Source == "" && !s.SourceRef.Valid()
	case PlacementSelectorTemplate:
		if s.ID == "" || len(s.ID) > 63 || len(s.Revision) != 67 || !strings.HasPrefix(s.Revision, "v1-") || s.Source != "" || s.SourceRef.Valid() {
			return false
		}
		for i, r := range s.ID {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
				continue
			}
			if r != '-' || i == 0 || i == len(s.ID)-1 {
				return false
			}
		}
		for _, r := range s.Revision[3:] {
			if r < '0' || r > '9' && r < 'a' || r > 'f' {
				return false
			}
		}
		return true
	case PlacementSelectorWorktree:
		return s.ID != "" && s.Revision == "" && s.Source != "" && s.SourceRef.Valid()
	default:
		return false
	}
}

// PlacementBindRequest contains the complete authorization context a provider
// needs to atomically authorize and resolve one placement record version.
type PlacementBindRequest struct {
	Selector  PlacementSelector
	Principal *session.Principal
	Scope     PlacementScope
	Operation PlacementOperation
	// BindingID is the final server-minted session identity. Providers that
	// allocate durable environments use it as their idempotency/reference key.
	BindingID session.SessionID
	// Capabilities is the validated execution capability request; empty asks
	// for the template's set.
	Capabilities []string
}

// PlacementMetadata is the bounded, display-safe provider projection returned
// with a binding. It contains no roots, locators, credentials, or authority.
type PlacementMetadata struct {
	Kind  string
	Label string
	// Branch is the short branch name, such as "feat/x", not a full ref.
	Branch   string
	Revision string
}

// PlacementBinding is the indivisible successful result of Bind.
type PlacementBinding struct {
	Environment tool.Environment
	Ref         session.EnvironmentRef
	Metadata    PlacementMetadata
	// GovernanceRoot is explicit trusted host context for project-scoped
	// governance, including permission, learning, and continuation partitioning.
	// It is independent of harness-context sources and of the execution namespace
	// exposed by Environment.Workspace().Root(). Non-local bindings leave it empty
	// when there is no host governance context; guest roots are never used as a
	// fallback. No-FS bindings always leave it empty.
	GovernanceRoot string
	// Commit publishes a provisional durable reference after the session store
	// definitively publishes the matching binding. Close aborts it only while Commit
	// has not succeeded; an ambiguous commit must remain recoverable.
	Commit func(context.Context) error
	// Close detaches a published placement binding. Service ownership is
	// transferred only after the session snapshot is durably created.
	Close func() error
	// Rollback permanently removes this exact unpublished placement. Providers
	// that provision durable state during Bind must supply it; it is never used
	// after publication or for ordinary EndSession teardown.
	Rollback func() error
	// AdmittedCapabilities is the provider-admitted execution capability set;
	// nil means the placement does not enforce capabilities.
	AdmittedCapabilities []string
}

type ExecutionRunRequest struct {
	Ref       session.EnvironmentRef
	Principal *session.Principal
	BindingID session.SessionID
	RunID     string
}

type ExecutionRunHandle interface {
	Environment() tool.Environment
	Renew(context.Context) error
	Release(context.Context) error
}

type ExecutionAccess interface {
	Applies(session.EnvironmentRef) bool
	AcquireRun(context.Context, ExecutionRunRequest) (ExecutionRunHandle, error)
}

// ExecutorAwaitRequest names the binding whose executor AwaitExecutor awaits.
type ExecutorAwaitRequest struct {
	Ref       session.EnvironmentRef
	Principal *session.Principal
	BindingID session.SessionID
}

// ExecutorAwaiter is an optional ExecutionAccess capability. AwaitExecutor
// returns nil once the provider no longer reports the executor as replacing,
// and an error when ctx ends first. It changes no state.
type ExecutorAwaiter interface {
	AwaitExecutor(context.Context, ExecutorAwaitRequest) error
}

// sourceWorkspace exposes the content-reading Workspace surface while refusing
// mutations and withholding optional namespace mutation capabilities.
type sourceWorkspace struct{ tool.Workspace }

func (*sourceWorkspace) CreateFile(context.Context, string, []byte) (tool.FileVersion, error) {
	return tool.FileVersion{}, tool.ErrFileOperationUnsupported
}

func (*sourceWorkspace) ReplaceFile(context.Context, string, tool.FileVersion, []byte) (tool.FileVersion, error) {
	return tool.FileVersion{}, tool.ErrFileOperationUnsupported
}

func (s *Service) executionWorkspaceAcquirer(owner *session.Principal, ref session.EnvironmentRef) ExecutionWorkspaceAcquirer {
	return func(ctx context.Context) (tool.Workspace, func() error, error) {
		if s == nil || s.placementBinder == nil || !ref.Valid() {
			return nil, nil, fmt.Errorf("acquire selected harness execution files: %w", ErrPlacementUnavailable)
		}
		if ref.Kind == session.EnvKindNoFS {
			return nil, nil, fmt.Errorf("selected harness source requires execution files; use an independent registered source or disable the selected source in operator policy: %w", ErrPlacementUnavailable)
		}
		binding, err := s.placementBinder.Reattach(ctx, PlacementReattachRequest{
			Ref: ref, Principal: owner.Clone(), Scope: s.cfg.PlacementScope,
		})
		if err != nil {
			s.logPlacementProviderError(ctx, "acquire harness source", err)
			return nil, nil, fmt.Errorf("acquire selected harness execution files: %w", err)
		}
		workspace := binding.Environment.Workspace()
		if workspace == nil {
			if binding.Close != nil {
				_ = binding.Close()
			}
			return nil, nil, fmt.Errorf("acquire selected harness execution files: %w", ErrInvalidPlacementBinding)
		}
		var once sync.Once
		var releaseErr error
		release := func() error {
			once.Do(func() {
				if binding.Close != nil {
					releaseErr = binding.Close()
				}
			})
			return releaseErr
		}
		return &sourceWorkspace{Workspace: workspace}, release, nil
	}
}

// PlacementProvider owns placement authorization, atomic binding resolution,
// and private environment construction.
type PlacementProvider interface {
	Bind(context.Context, PlacementBindRequest) (PlacementBinding, error)
}

type PlacementSuccessorRequest struct {
	Ref                  session.EnvironmentRef
	Principal            *session.Principal
	SourceBindingID      session.SessionID
	DestinationBindingID session.SessionID
	// Capabilities is the source session's recorded set, requested for the
	// successor; nil when the source recorded none.
	Capabilities []string
}

type ReferenceDeleteHandle interface {
	Confirm(context.Context) error
	Cancel(context.Context) error
}
type ReferenceLifecycle interface {
	Applies(session.EnvironmentRef) bool
	PrepareReferenceDelete(context.Context, PlacementSuccessorRequest) (ReferenceDeleteHandle, error)
}

// ReferenceIntent is the owner-attested, exact provider operation retained after
// an ambiguous publication or deletion outcome.
type ReferenceIntent struct {
	Ref             session.EnvironmentRef
	Principal       *session.Principal
	BindingID       session.SessionID
	SourceBindingID session.SessionID
	OperationID     string
	PendingDelete   bool
}

// ReferenceIntentLifecycle is the optional host reconciliation seam. Its list is
// scoped by the provider to the authenticated mTLS client and bounded by limit.
type ReferenceIntentLifecycle interface {
	ListReferenceIntents(context.Context, int) ([]ReferenceIntent, error)
	CommitReferenceIntent(context.Context, ReferenceIntent) error
	ConfirmReferenceIntentDelete(context.Context, ReferenceIntent) error
	CancelReferenceIntentDelete(context.Context, ReferenceIntent) error
}

type PlacementSuccessorReservoir interface {
	ReserveSuccessor(context.Context, PlacementSuccessorRequest) (PlacementBinding, error)
}

// PlacementDiscoveryRequest scopes alternate-worktree discovery to an owned
// source and its exact current placement.
type PlacementDiscoveryRequest struct {
	Source    session.SessionID
	SourceRef session.EnvironmentRef
	Principal *session.Principal
	Scope     PlacementScope
}

// PlacementDiscoverer is the provider-owned discovery capability. Worktree
// availability is derived only from the mandatory PlacementProvider implementing
// this interface; there is no independent Config discovery seam.
type PlacementDiscoverer interface {
	ListWorktrees(context.Context, PlacementDiscoveryRequest) ([]ScopedWorktree, error)
}

// PlacementReattacher is the exact persisted-ref half of a placement provider.
// It is separate from PlacementProvider so legacy providers cannot accidentally
// receive a reattachment request through Bind and follow their current default.
type PlacementReattacher interface {
	Reattach(context.Context, PlacementReattachRequest) (PlacementBinding, error)
}

// PlacementDeleteRequest authorizes cleanup of one exact schedule-owned
// placement. It contains no path and cannot select a current default.
type PlacementDeleteRequest struct {
	Ref       session.EnvironmentRef
	Principal *session.Principal
	Scope     PlacementScope
}

// PlacementDeleteResult reports whether cleanup retained dirty worktree state.
type PlacementDeleteResult struct {
	Retained bool
}

// PlacementDeleter is the optional exact-ref cleanup capability used only for
// placements durably marked as owned by an independent schedule.
type PlacementDeleter interface {
	DeletePlacement(context.Context, PlacementDeleteRequest) (PlacementDeleteResult, error)
}

// PlacementReattachRequest carries the trusted authorization context and the
// exact durable identity to reattach. Ref must include Kind, ID, and Revision.
type PlacementReattachRequest struct {
	Ref       session.EnvironmentRef
	Principal *session.Principal
	Scope     PlacementScope
	// BindingID identifies the durable reference being reattached.
	BindingID session.SessionID
}

// PlacementValidator performs side-effect-free startup validation. Providers
// whose Bind allocates resources implement this seam so preflight never binds.
type PlacementValidator interface {
	ValidatePlacement(context.Context) error
}

// PlacementBinder is the server-owned choke point around one deployment
// provider. It exposes no registry, inventory, signer, cache, or split
// authorization/resolution operation.
type PlacementBinder struct {
	provider PlacementProvider
}

type placementProviderError struct {
	public error
	cause  error
}

func (e *placementProviderError) Error() string { return e.public.Error() }
func (e *placementProviderError) Unwrap() error { return e.public }

func sanitizePlacementProviderError(err error) error {
	if err == nil {
		return nil
	}
	public := ErrPlacementUnavailable
	var readinessErr *placementReadinessError
	var refusal *ExecutionCapabilityRefusal
	if errors.As(err, &readinessErr) {
		public = readinessErr
	} else if errors.As(err, &refusal) {
		reason := sanitizedPlacementDiagnosticCause(errors.New(refusal.Reason))
		public = &ExecutionCapabilityRefusal{Reason: reason}
	} else {
		for _, candidate := range []error{
			ErrInvalidPlacementSelection, ErrPlacementNotFound, ErrPlacementStale,
			ErrExecutorReplacing, ErrPlacementUnavailable, ErrPlacementChanged,
			ErrInvalidPlacementBinding,
		} {
			if errors.Is(err, candidate) {
				public = candidate
				break
			}
		}
	}
	return &placementProviderError{public: public, cause: err}
}

func sanitizedPlacementDiagnosticCause(err error) string {
	words := strings.Fields(session.ToValidUTF8(err.Error()))
	for i, word := range words {
		if strings.ContainsAny(word, `/\\`) {
			words[i] = "[redacted]"
		}
	}
	detail := strings.Join(words, " ")
	if utf8.RuneCountInString(detail) > maxPlacementDetailRunes {
		detail = string([]rune(detail)[:maxPlacementDetailRunes])
	}
	return detail
}

func (s *Service) logPlacementProviderError(ctx context.Context, operation string, err error) {
	var providerErr *placementProviderError
	if s == nil || s.cfg.Diagnostics == nil || !errors.As(err, &providerErr) {
		return
	}
	s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "placement provider operation failed", "operation", operation, "cause", sanitizedPlacementDiagnosticCause(providerErr.cause))
}

func (s *Service) logDiscoveryError(ctx context.Context, operation string, err error) {
	if s == nil || s.cfg.Diagnostics == nil || err == nil {
		return
	}
	s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "placement discovery failed", "operation", operation, "cause", sanitizedPlacementDiagnosticCause(err))
}

// NewPlacementBinder constructs the binding choke point.
func NewPlacementBinder(provider PlacementProvider) (*PlacementBinder, error) {
	if provider == nil {
		return nil, fmt.Errorf("%w: PlacementProvider is required", ErrConfig)
	}
	return &PlacementBinder{provider: provider}, nil
}

func configuredPlacementBinder(cfg Config) (*PlacementBinder, error) {
	if cfg.PlacementProvider == nil {
		return nil, fmt.Errorf("%w: PlacementProvider is required", ErrConfig)
	}
	if cfg.PlacementScope == "" {
		return nil, fmt.Errorf("%w: PlacementScope is required with PlacementProvider", ErrConfig)
	}
	return NewPlacementBinder(cfg.PlacementProvider)
}

func (s *Service) bindPlacementForCreate(
	ctx context.Context,
	selector PlacementSelector,
	profile SessionProfile,
	owner *session.Principal,
	bindingID session.SessionID,
	capabilities []string,
) (string, *PlacementBinding, error) {
	binding, err := s.placementBinder.Bind(ctx, PlacementBindRequest{
		Selector: selector, Principal: owner, Scope: s.cfg.PlacementScope,
		Operation: PlacementOperationCreate, BindingID: bindingID,
		Capabilities: slices.Clone(capabilities),
	})
	if err != nil {
		s.logPlacementProviderError(ctx, "bind", err)
		return "", nil, err
	}
	if err := checkAdmittedCapabilities(capabilities, binding.AdmittedCapabilities); err != nil {
		rollbackUnpublishedPlacement(s, &binding)
		return "", nil, err
	}
	executionRoot := binding.Environment.Workspace().Root()
	if profile == ProfileNoFS && executionRoot != "" {
		rollbackUnpublishedPlacement(s, &binding)
		return "", nil, ErrInvalidPlacementBinding
	}
	governanceRoot, err := PlacementGovernanceRoot(binding)
	if err != nil {
		rollbackUnpublishedPlacement(s, &binding)
		return "", nil, err
	}
	return governanceRoot, &binding, nil
}

func (s *Service) persistPlacedCreatedSession(ctx context.Context, sess *session.Session, owner *session.Principal, request *createRequest, placement *PlacementBinding) (*session.Session, error) {
	if placement != nil {
		sess.Placement = canonicalPlacementMetadata(*placement)
	}
	if !sess.EnvironmentRef.Valid() {
		return nil, fmt.Errorf("%w: placement did not provide an exact environment ref", ErrInvalidPlacementBinding)
	}
	persisted, err := s.persistCreatedSession(ctx, sess, owner, request)
	if err != nil || placement == nil || placement.Commit == nil {
		return persisted, err
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := placement.Commit(commitCtx); err != nil {
		s.logPlacementProviderError(ctx, "commit reference", err)
		return persisted, fmt.Errorf("%w: session %q persisted but reference publication must be retried", ErrInternal, sess.ID)
	}
	return persisted, nil
}

type schedulePlacement struct {
	ref      session.EnvironmentRef
	scope    string
	profile  SessionProfile
	owned    bool
	release  func() error
	rollback func(context.Context) error
}

func (s *Service) resolveSchedulePlacement(ctx context.Context, ref session.EnvironmentRef, origin session.SessionID, profile SessionProfile) (schedulePlacement, error) {
	if profile == ProfileNoFS {
		binding, err := s.BindPlacement(ctx, NoFSPlacement(), PlacementOperationCreate)
		if err != nil {
			return schedulePlacement{}, err
		}
		return schedulePlacement{ref: binding.Ref, scope: string(s.cfg.PlacementScope), profile: ProfileNoFS, release: binding.Close}, nil
	}
	if profile != ProfileDefault {
		return schedulePlacement{}, fmt.Errorf("%w: unknown schedule profile %q", ErrInvalidArgument, profile)
	}
	var binding PlacementBinding
	var err error
	newBinding := !ref.Valid()
	if newBinding && s.cfg.ExecutionAccess != nil {
		return schedulePlacement{}, fmt.Errorf("%w: independent native schedules require durable reference ownership", ErrFailedPrecondition)
	}
	if ref.Valid() {
		if origin != "" && s.cfg.ExecutionAccess != nil && s.cfg.ExecutionAccess.Applies(ref) {
			var source *session.Session
			source, err = s.GetSession(ctx, origin)
			if err != nil || source.EnvironmentRef != ref {
				return schedulePlacement{}, ErrPlacementNotFound
			}
			binding, err = s.ReattachPlacementForBinding(ctx, ref, origin)
		} else {
			binding, err = s.ReattachPlacement(ctx, ref)
		}
	} else {
		binding, err = s.BindPlacement(ctx, DefaultPlacement(), PlacementOperationCreate)
	}
	if err != nil {
		return schedulePlacement{}, err
	}
	deleter, canDelete := s.cfg.PlacementProvider.(PlacementDeleter)
	owned := newBinding && canDelete && binding.Ref.Kind != session.EnvKindLocal && binding.Ref.Kind != session.EnvKindNoFS
	resolved := schedulePlacement{
		ref: binding.Ref, scope: string(s.cfg.PlacementScope), profile: ProfileDefault,
		owned: owned, release: binding.Close,
	}
	if owned {
		owner := session.PrincipalFromContext(ctx)
		resolved.rollback = func(cleanupCtx context.Context) error {
			_, deleteErr := deleter.DeletePlacement(cleanupCtx, PlacementDeleteRequest{Ref: binding.Ref, Principal: owner, Scope: s.cfg.PlacementScope})
			return deleteErr
		}
	}
	return resolved, nil
}

// ScheduleFirePlacement reauthorizes the stored placement; a borrowed native
// schedule additionally reserves a distinct reference for the fire session.
// Session creation owns rollback and commit of the returned binding.
func (s *Service) ScheduleFirePlacement(ctx context.Context, spec port.ScheduleSpec, fireID session.SessionID) (PlacementBinding, error) {
	if s.cfg.ExecutionAccess == nil || !s.cfg.ExecutionAccess.Applies(spec.EnvironmentRef) {
		return s.ReattachPlacementInScope(ctx, spec.EnvironmentRef, spec.PlacementScope)
	}
	if spec.OriginSessionID == "" || fireID == "" || spec.PlacementScope == "" || PlacementScope(spec.PlacementScope) != s.cfg.PlacementScope {
		return PlacementBinding{}, ErrPlacementNotFound
	}
	owner := session.PrincipalFromContext(ctx)
	if spec.Owner == nil || !spec.Owner.SameIdentity(owner) {
		return PlacementBinding{}, ErrPlacementNotFound
	}
	source, err := s.GetSession(ctx, spec.OriginSessionID)
	if err != nil || source.EnvironmentRef != spec.EnvironmentRef || source.Owner == nil || !source.Owner.SameIdentity(spec.Owner) {
		return PlacementBinding{}, ErrPlacementNotFound
	}
	requested := s.fireCapabilities(source)
	if err := s.refuseDisabledCapabilities(requested); err != nil {
		return PlacementBinding{}, err
	}
	binding, err := s.successorPlacement(ctx, source, SuccessorPlacement{}, fireID, requested)
	if err != nil {
		s.logPlacementProviderError(ctx, "reserve schedule fire", err)
		return PlacementBinding{}, sanitizePlacementProviderError(err)
	}
	if err := checkAdmittedCapabilities(requested, binding.AdmittedCapabilities); err != nil {
		rollbackUnpublishedPlacement(s, &binding)
		return PlacementBinding{}, err
	}
	if requested != nil {
		binding.AdmittedCapabilities = requested
	}
	if binding.Ref != spec.EnvironmentRef {
		rollbackUnpublishedPlacement(s, &binding)
		return PlacementBinding{}, ErrInvalidPlacementBinding
	}
	if err := validatePlacementBinding(binding); err != nil {
		rollbackUnpublishedPlacement(s, &binding)
		return PlacementBinding{}, err
	}
	return binding, nil
}

func (s *Service) deleteSchedulePlacement(ctx context.Context, ref session.EnvironmentRef, scope string) (bool, error) {
	if scope != string(s.cfg.PlacementScope) || !ref.Valid() {
		return false, ErrPlacementNotFound
	}
	deleter, ok := s.cfg.PlacementProvider.(PlacementDeleter)
	if !ok {
		return false, ErrPlacementUnavailable
	}
	result, err := deleter.DeletePlacement(ctx, PlacementDeleteRequest{
		Ref: ref, Principal: session.PrincipalFromContext(ctx), Scope: s.cfg.PlacementScope,
	})
	return result.Retained, sanitizePlacementProviderError(err)
}

type servicePlacementAttachment struct {
	binding PlacementBinding
	refs    int
}

func (s *Service) releasePlacementAttachment(ref session.EnvironmentRef) error {
	s.placementAttachMu.Lock()
	attachment := s.attachedPlacements[ref]
	if attachment == nil {
		s.placementAttachMu.Unlock()
		return nil
	}
	attachment.refs--
	if attachment.refs > 0 {
		s.placementAttachMu.Unlock()
		return nil
	}
	delete(s.attachedPlacements, ref)
	closeFn := attachment.binding.Close
	s.placementAttachMu.Unlock()
	if closeFn != nil {
		return closeFn()
	}
	return nil
}

func (s *Service) installSessionPlacement(id session.SessionID, binding PlacementBinding, environmentOverride bool) {
	if binding.Close == nil {
		if binding.Ref.Kind == session.EnvKindNoFS || environmentOverride {
			s.setSessionEnvironment(id, binding.Environment, nil)
		}
		return
	}
	var redundantClose func() error
	s.placementAttachMu.Lock()
	attachment := s.attachedPlacements[binding.Ref]
	if attachment == nil {
		owned := binding
		owned.Rollback = nil
		attachment = &servicePlacementAttachment{binding: owned}
		s.attachedPlacements[binding.Ref] = attachment
	} else {
		redundantClose = binding.Close
	}
	attachment.refs++
	s.placementAttachMu.Unlock()
	// A reserved successor sharing the source's environment must be committed
	// before its Close runs: Close aborts an unpublished reference.
	if redundantClose != nil && binding.Commit == nil {
		_ = redundantClose()
		redundantClose = nil
	}

	var once sync.Once
	release := func() error {
		var err error
		once.Do(func() {
			err = s.releasePlacementAttachment(binding.Ref)
			if redundantClose != nil {
				err = errors.Join(err, redundantClose())
			}
		})
		return err
	}
	s.setSessionEnvironment(id, binding.Environment, release)
}

// sessionPlacement returns the Service-owned exact attachment for a persisted
// session. Repeated and concurrent borrowers share it; only lifecycle teardown
// owns the detach callback.
func (s *Service) sessionPlacement(ctx context.Context, sess *session.Session) (PlacementBinding, error) {
	s.placementAttachMu.Lock()
	s.mu.Lock()
	env, registered := s.sessionEnvironments[sess.ID]
	attachment := s.attachedPlacements[sess.EnvironmentRef]
	s.mu.Unlock()
	if attachment != nil && registered {
		binding := attachment.binding
		binding.Environment = env
		binding.Close = nil
		s.placementAttachMu.Unlock()
		return binding, nil
	}
	if attachment != nil {
		attachment.refs++
		binding := attachment.binding
		s.placementAttachMu.Unlock()
		var once sync.Once
		release := func() error {
			var err error
			once.Do(func() { err = s.releasePlacementAttachment(sess.EnvironmentRef) })
			return err
		}
		s.setSessionEnvironment(sess.ID, binding.Environment, release)
		binding.Close = nil
		return binding, nil
	}
	binding, err := s.ReattachPlacementForBinding(ctx, sess.EnvironmentRef, sess.ID)
	if err != nil {
		s.placementAttachMu.Unlock()
		return PlacementBinding{}, err
	}
	if binding.Close == nil {
		s.placementAttachMu.Unlock()
		return binding, nil
	}
	owned := binding
	owned.Rollback = nil
	s.attachedPlacements[binding.Ref] = &servicePlacementAttachment{binding: owned, refs: 1}
	s.placementAttachMu.Unlock()
	var once sync.Once
	release := func() error {
		var err error
		once.Do(func() { err = s.releasePlacementAttachment(binding.Ref) })
		return err
	}
	s.setSessionEnvironment(sess.ID, binding.Environment, release)
	binding.Close = nil
	return binding, nil
}

func (s *Service) borrowSessionPlacement(ctx context.Context, sess *session.Session) (PlacementBinding, func(), error) {
	binding, err := s.sessionPlacement(ctx, sess)
	if err != nil {
		return PlacementBinding{}, nil, err
	}
	s.placementAttachMu.Lock()
	attachment := s.attachedPlacements[binding.Ref]
	if attachment == nil {
		s.placementAttachMu.Unlock()
		var once sync.Once
		return binding, func() {
			once.Do(func() {
				if binding.Close != nil {
					_ = binding.Close()
				}
			})
		}, nil
	}
	attachment.refs++
	s.placementAttachMu.Unlock()
	var once sync.Once
	return binding, func() { once.Do(func() { _ = s.releasePlacementAttachment(binding.Ref) }) }, nil
}

func (s *Service) privateGovernanceRoot(ctx context.Context, sess *session.Session) (string, error) {
	binding, release, err := s.borrowSessionPlacement(ctx, sess)
	if err != nil {
		return "", err
	}
	defer release()
	return PlacementGovernanceRoot(binding)
}

// PlacementGovernanceRoot returns explicit host-side governance context when
// provided. A non-local empty root means no host governance context and never
// falls back to the execution namespace; local bindings fall back to the
// execution root for governance.
func PlacementGovernanceRoot(binding PlacementBinding) (string, error) {
	if binding.Ref.Kind == session.EnvKindNoFS {
		if binding.GovernanceRoot != "" {
			return "", ErrInvalidPlacementBinding
		}
		return "", nil
	}
	if binding.GovernanceRoot != "" {
		return binding.GovernanceRoot, nil
	}
	// Local providers expose one host namespace for both execution and
	// governance. Preserve that internal compatibility without ever treating
	// a non-local guest root (notably microVM /workspace) as a host path.
	if binding.Ref.Kind == session.EnvKindLocal {
		return binding.Environment.Workspace().Root(), nil
	}
	// Remote placements may intentionally have no host-side project context.
	return "", nil
}

// Bind validates the request, delegates exactly one atomic operation to the
// provider, then validates that the returned environment and exact ref agree.
func (b *PlacementBinder) Bind(ctx context.Context, req PlacementBindRequest) (PlacementBinding, error) {
	if b == nil || b.provider == nil {
		return PlacementBinding{}, fmt.Errorf("%w: PlacementProvider is required", ErrConfig)
	}
	if !req.Selector.Valid() || req.Scope == "" || !validPlacementOperation(req.Operation) {
		return PlacementBinding{}, ErrInvalidPlacementSelection
	}

	binding, err := b.provider.Bind(ctx, clonePlacementRequest(req))
	if err != nil {
		return PlacementBinding{}, sanitizePlacementProviderError(err)
	}
	if err := validatePlacementBinding(binding); err != nil {
		if binding.Rollback != nil {
			_ = binding.Rollback()
		} else {
			discardPlacementBinding(binding)
		}
		return PlacementBinding{}, err
	}
	return binding, nil
}

// Reattach resolves only the exact persisted ref. Providers without the
// explicit reattachment capability fail closed; Bind is never used as fallback.
func (b *PlacementBinder) Reattach(ctx context.Context, req PlacementReattachRequest) (PlacementBinding, error) {
	if b == nil || b.provider == nil {
		return PlacementBinding{}, fmt.Errorf("%w: PlacementProvider is required", ErrConfig)
	}
	if !req.Ref.Valid() || req.Scope == "" {
		return PlacementBinding{}, ErrInvalidPlacementSelection
	}
	provider, ok := b.provider.(PlacementReattacher)
	if !ok {
		return PlacementBinding{}, fmt.Errorf("%w: PlacementProvider does not support exact reattachment", ErrPlacementUnavailable)
	}
	req.Principal = req.Principal.Clone()
	binding, err := provider.Reattach(ctx, req)
	if err != nil {
		return PlacementBinding{}, sanitizePlacementProviderError(err)
	}
	if binding.Ref != req.Ref {
		discardPlacementBinding(binding)
		return PlacementBinding{}, ErrInvalidPlacementBinding
	}
	if err := validatePlacementBinding(binding); err != nil {
		discardPlacementBinding(binding)
		return PlacementBinding{}, err
	}
	return binding, nil
}

func rollbackUnpublishedPlacement(s *Service, binding *PlacementBinding) {
	if binding == nil {
		return
	}
	if binding.Rollback != nil {
		if err := binding.Rollback(); err != nil && s.cfg.Diagnostics != nil {
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "unpublished placement rollback failed; exact placement retained for recovery")
		}
		return
	}
	if binding.Close != nil {
		_ = binding.Close()
	}
}

func discardPlacementBinding(binding PlacementBinding) {
	if binding.Close != nil {
		_ = binding.Close()
	}
}

func clonePlacementRequest(req PlacementBindRequest) PlacementBindRequest {
	req.Principal = req.Principal.Clone()
	req.Capabilities = slices.Clone(req.Capabilities)
	return req
}

func validPlacementOperation(operation PlacementOperation) bool {
	return operation == PlacementOperationCreate || operation == PlacementOperationSuccessor
}

const (
	maxPlacementKindRunes     = 64
	maxPlacementIdentityRunes = 256
	maxPlacementNameRunes     = 128
	maxPlacementDetailRunes   = 512
)

type boundWorkspaceRunner interface {
	BoundWorkspaceRoot() string
}

func validatePlacementBinding(binding PlacementBinding) error {
	if !binding.Ref.Valid() ||
		!safePlacementText(string(binding.Ref.Kind), maxPlacementKindRunes) ||
		!safePlacementText(binding.Ref.ID, maxPlacementIdentityRunes) ||
		!safePlacementText(binding.Ref.Revision, maxPlacementIdentityRunes) {
		return ErrInvalidPlacementBinding
	}
	if binding.Environment.Workspace() == nil {
		return ErrInvalidPlacementBinding
	}
	if binding.Environment.Ref() != binding.Ref {
		return ErrInvalidPlacementBinding
	}
	if binding.Ref.Kind == session.EnvKindNoFS && binding.GovernanceRoot != "" {
		return ErrInvalidPlacementBinding
	}
	if runner := binding.Environment.CommandRunner(); runner != nil {
		bound, ok := runner.(boundWorkspaceRunner)
		if !ok || bound.BoundWorkspaceRoot() != binding.Environment.Workspace().Root() {
			return ErrInvalidPlacementBinding
		}
	}
	return nil
}

func safePlacementText(value string, maxRunes int) bool {
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxRunes {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func canonicalPlacementMetadata(binding PlacementBinding) session.PlacementMetadata {
	return session.PlacementMetadata{
		Kind:     sanitizePlacementDisplay(string(binding.Ref.Kind), maxPlacementKindRunes),
		Label:    sanitizePlacementLabel(binding.Metadata.Label, binding.Metadata.Branch),
		Branch:   sanitizePlacementBranch(binding.Metadata.Branch),
		Revision: sanitizePlacementDisplay(binding.Metadata.Revision, maxPlacementIdentityRunes),
	}
}

func sanitizePlacementDisplay(value string, maxRunes int) string {
	value = cleanPlacementText(value, maxRunes)
	if strings.ContainsAny(value, `/\\`) || strings.HasPrefix(value, "..") ||
		(len(value) >= 2 && value[1] == ':') {
		return ""
	}
	return value
}

// sanitizePlacementBranch keeps a well-formed branch name such as "feat/x".
// The branch rules exclude absolute paths, ".." traversal, backslashes, and
// drive letters, but not relative path-shaped names, so providers must
// supply real short branch names. It validates the whole name before capping
// its length, so a cut never decides whether the name is accepted.
func sanitizePlacementBranch(value string) string {
	value = cleanPlacementText(value, math.MaxInt)
	if !validBranchName(value) {
		return ""
	}
	return truncateRunes(value, maxPlacementNameRunes)
}

// sanitizePlacementLabel relaxes the path guard only for a label that is the
// branch itself; any other slash-bearing label stays blank.
func sanitizePlacementLabel(label, branch string) string {
	if got := sanitizePlacementDisplay(label, maxPlacementNameRunes); got != "" || label != branch {
		return got
	}
	return sanitizePlacementBranch(branch)
}

func cleanPlacementText(value string, maxRunes int) string {
	value = session.ToValidUTF8(value)
	var b strings.Builder
	for _, r := range value {
		if !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r) {
			b.WriteRune(r)
		}
	}
	return truncateRunes(strings.TrimSpace(b.String()), maxRunes)
}

func truncateRunes(value string, maxRunes int) string {
	if runes := []rune(value); len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return value
}

// validBranchName reports whether name passes the character and component
// rules of `git check-ref-format --branch`. Callers strip control runes
// first; it does not reject "HEAD".
func validBranchName(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsAny(name, ` ~^:?*[\`) {
		return false
	}
	for _, component := range strings.Split(name, "/") {
		if component == "" || strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return true
}
