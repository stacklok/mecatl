package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/cronparse"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// schedule_manager.go is the STORE-SHAPED schedule manager: the
// validated create/read/update/fire seam lives on a standalone value
// constructable from a port.SessionStore + a now-func ALONE, BEFORE the
// *Service exists. The manager holds the ScheduleStore (either an explicit
// override passed via ScheduleManagerConfig.ScheduleStore — the
// --schedule-store-url composition path — or type-asserted off the session
// store via the scheduleStoreProvider accessor), the cadence floor, the shared
// model-inventory pointer
// (selector validation reads *models.Load()), and the late-set in-process
// scheduler (FireNow). *server.Service delegates its nine port.ScheduleManager
// methods + GetFire to this manager — the RPC surface
// (grpc_schedule.go, the REST /v1/schedules handlers, the mecatui /schedule
// overlay) is byte-identical; the create-seam (validateScheduleSpec +
// applyScheduleDefaults + the origin/selector/cadence checks) moved verbatim
// from *Service, one seam, one truth.
//
// The manager is OPTIONAL: a store that backs no ScheduleStore (the in-memory
// memstore default) yields a nil/absent manager — the honest no-scheduling
// path, matching ServerCapabilities.Scheduling. The constructor returns nil in
// that case so the capabilities gate (scheduleStore() != nil) and the tool
// registration agree.

// ScheduleManagerConfig is the pre-Service construction input for a
// scheduleManager: the plain inputs available before buildEngine.
// Store is a port.SessionStore; the ScheduleStore is type-asserted off it via
// the scheduleStoreProvider accessor (the jsonlstore + redisstore expose one).
// ScheduleStore is the OPTIONAL explicit override (the --schedule-store-url
// composition path): when non-nil it WINS over the accessor discovery, so a
// driver-backed registry backs the in-chat Schedule TOOL too — the registry is
// a remote driver, NOT the session store's own accessor, so the tool + tick
// loop + fire path share the ONE resolveScheduleStore resolution (no
// split-brain with an accessor-ful store + the override, and no absent tool
// with an accessor-less store + the override). When nil, behaviour is
// byte-identical to the accessor discovery (the pre-override posture).
// Now is the now-func (the same clock the Service uses). Models is the SHARED
// model-inventory pointer (selector validation reads *models.Load()); the
// Service passes its own pointer so SetModels keeps working with no second
// copy. Diagnostics is the operational diagnostic seam; nil-safe. A store that
// backs no ScheduleStore yields a nil manager (NewScheduleManager returns nil).
type ScheduleManagerConfig struct {
	// Store is the port.SessionStore the schedule's origin validation reads
	// (validateScheduleOrigin). It is also the ScheduleStore discovery source
	// when ScheduleStore is nil (the scheduleStoreProvider accessor).
	Store port.SessionStore
	// ScheduleStore is the OPTIONAL explicit port.ScheduleStore override (the
	// --schedule-store-url composition path). When non-nil it WINS over the
	// Store type-assertion discovery: the registry is a remote driver, not the
	// session store's own accessor, so the in-chat Schedule tool + the tick
	// loop + the fire path all share the ONE resolveScheduleStore resolution.
	// When nil, behaviour is byte-identical to the accessor discovery.
	ScheduleStore  port.ScheduleStore
	Now            func() time.Time
	ModelInventory ModelInventory
	Models         *atomic.Pointer[[]*mecatlv1.ModelInfo]
	Diagnostics    port.Diagnostics
	// OwnershipEnforced mirrors server.Config.OwnershipEnforced (true only when
	// the request edge has a verifier wired). It gates whether the manager
	// namespaces the store-facing schedule key by verified caller (issue #368):
	// a schedule Name is a caller-chosen, human-readable
	// key exactly like a memory key, so two DIFFERENT owners may legitimately
	// pick the identical name without colliding — mirroring
	// memory.CallerStore's owner-digest scheme. When false (no verifier wired,
	// or a standalone-constructed manager that leaves this unset), the key is
	// BYTE-IDENTICAL to today: the bare literal name, one flat namespace.
	OwnershipEnforced bool
}

// scheduleManager is the store-shaped schedule create/read/update/fire seam.
// It is the single truth the *Service delegates to: the nine
// port.ScheduleManager verbs + GetFire. It holds the
// ScheduleStore (type-asserted at construction), the session store (origin
// validation reads store.Load), a now-func, the cadence floor, the late-set
// in-process scheduler, diagnostics, and the shared
// model-inventory pointer. A nil scheduler (the byte-identical default) means
// FireNow distinguishes ErrNoScheduleStore (no store) from
// ErrSchedulerNotRunning (store present, no tick loop). The cadence floor
// guards the SHARED validateScheduleSpec whether or not the tick loop runs (a
// --no-scheduler deployment still manages schedules manually through this
// seam).
type scheduleManager struct {
	// writeMu serializes writes to one schedule's record; see lockSchedule.
	writeMu keyedMutex
	// store is the port.SessionStore the schedule's origin validation reads
	// (validateScheduleOrigin: a non-empty OriginSessionID must name an existing
	// session the fire's terminal result will be delivered to). It is the SAME
	// store the Service was configured with (cfg.Store).
	store port.SessionStore
	// schedStore is the ScheduleStore backing the manager. It is EITHER the
	// explicit ScheduleStore override from ScheduleManagerConfig (the
	// --schedule-store-url composition path — the registry is a remote driver)
	// OR the ScheduleStore type-asserted off store at construction (the
	// scheduleStoreProvider accessor). nil is impossible on a constructed
	// manager — NewScheduleManager returns nil when NEITHER yields a store
	// (the honest no-scheduling path).
	schedStore port.ScheduleStore
	// now is the now-func (the same clock the Service uses). Stamped on
	// create/update and passed to the scheduler's FireNow.
	now func() time.Time
	// scheduleMinIntervalNanos is the scheduler cadence floor (the
	// create-seam half of scheduler.Config.MinInterval): a schedule whose
	// cadence is tighter is rejected fail-closed by validateScheduleSpec. 0 =
	// no floor (the byte-identical pre-floor posture). An atomic so the
	// composition-time SetScheduleMinInterval is race-free against a create
	// already in flight.
	scheduleMinIntervalNanos atomic.Int64
	// scheduler is the OPTIONAL late-set in-process scheduled-tasks tick loop
	// (issue #189). SetScheduler late-binds it AFTER the manager is
	// constructed (buildScheduler needs the Service for the FireFunc, so the
	// scheduler is built AFTER NewService and attached here). nil when no
	// scheduler is wired (the byte-identical default — FireNow distinguishes
	// ErrNoScheduleStore from ErrSchedulerNotRunning).
	scheduler atomic.Pointer[ScheduleFirer]
	// revokeGrant ends a schedule's grants at the identity broker, by the ID
	// the broker knows the schedule by. DeleteSchedule calls it with deleted
	// false before it removes the record, where a failure stops the delete so
	// the owner can retry, and with deleted true once the record is gone,
	// where nothing is left to retry. nil without an identity broker.
	revokeGrant func(ctx context.Context, scheduleID string, deleted bool) error
	// setupStatus reads a schedule's setup status from the identity broker,
	// through the owning Service; see ScheduleSetupStatus. nil where schedule
	// setup is unavailable.
	setupStatus func(ctx context.Context, sched port.Schedule) *ScheduleSetupStatus
	// diag is the operational diagnostics sink. nil-safe.
	diag port.Diagnostics
	// inventory is the pure Build-owned reader. models is used only by
	// standalone fixtures without an inventory; it is never a mirrored writer.
	inventory ModelInventory
	models    *atomic.Pointer[[]*mecatlv1.ModelInfo]
	// ownershipEnforced mirrors ScheduleManagerConfig.OwnershipEnforced — see
	// its doc. Gates physicalScheduleName's owner-prefixing.
	ownershipEnforced bool
	// placementForCreate atomically resolves or exactly reauthorizes durable
	// schedule placement through the owning Service. The returned ref and scope
	// are private store state; neither is accepted from public schedule mappings.
	placementForCreate func(context.Context, session.EnvironmentRef, session.SessionID, SessionProfile) (schedulePlacement, error)
	// deletePlacement removes only an exact schedule-owned placement. Borrowed,
	// no-FS, host-local, and legacy-ambiguous records never call it.
	deletePlacement func(context.Context, session.EnvironmentRef, string) (bool, error)
}

// scheduleStoreProvider is the accessor the jsonlstore + redisstore expose:
// the ScheduleStore is discovered by type-asserting the configured store for a
// ScheduleStore() method returning a port.ScheduleStore (or nil). A store that
// does not expose the accessor (or returns nil) has no schedule support — the
// byte-identical no-scheduling path. The SAME accessor buildScheduler uses.
type scheduleStoreProvider interface {
	ScheduleStore() port.ScheduleStore
}

// scheduleStoreFrom type-asserts store for a ScheduleStore via the
// scheduleStoreProvider accessor (the jsonlstore + redisstore expose one).
// Returns nil when the store does not expose the accessor or returns nil — the
// honest no-scheduling path, matching ServerCapabilities.Scheduling. It is the
// FALLBACK discovery when ScheduleManagerConfig.ScheduleStore (the explicit
// override) is nil; the single discovery site (the manager constructor + the
// Service's self-construct fallback share it).
func scheduleStoreFrom(store port.SessionStore) port.ScheduleStore {
	if store == nil {
		return nil
	}
	if p, ok := store.(scheduleStoreProvider); ok {
		return p.ScheduleStore()
	}
	return nil
}

// ScheduleManagerImpl exposes the concrete manager type to the COMPOSITION
// layer (internal/app) only: buildEngine must thread the ONE manager it
// constructs through to server.Config.ScheduleManager, and an interface-typed
// round-trip would re-introduce the typed-nil hazard (a nil *scheduleManager
// boxed in a non-nil port.ScheduleManager defeats the mgr == nil honest-absence
// gate). Consumers still interact with the manager via the port.ScheduleManager
// interface; the alias exists ONLY so the concrete value crosses the adapter
// boundary with its nil-ness intact. It adds no methods to the public surface
// beyond what port.ScheduleManager already declares.
type ScheduleManagerImpl = scheduleManager

// NewScheduleManager constructs a scheduleManager from the plain pre-Service
// inputs: a port.SessionStore + a now-func ALONE (no *Service value
// required, resolvable before buildEngine). It resolves the ScheduleStore as
// follows: when ScheduleManagerConfig.ScheduleStore is non-nil (the
// --schedule-store-url composition override) it WINS — the registry is a remote
// driver, not the session store's own accessor, so the in-chat Schedule tool +
// the tick loop + the fire path share the ONE resolveScheduleStore resolution;
// otherwise the store is type-asserted for a ScheduleStore via the
// scheduleStoreProvider accessor (the jsonlstore + redisstore expose one). A
// store that backs no ScheduleStore AND carries no override (the in-memory
// memstore) yields a nil/absent manager — the honest no-scheduling path,
// matching ServerCapabilities.Scheduling. The returned manager satisfies
// port.ScheduleManager (all nine verbs) and is the single truth the *Service
// delegates to.
//
// Models is OPTIONAL: a standalone-constructed manager (no Models pointer)
// admits only the empty selector (an empty inventory) — composition passes
// the Service's own pointer so SetModels keeps working with no second copy.
// Diagnostics is OPTIONAL and nil-safe.
//
//nolint:revive // intentional unexported return: the manager is an adapter-internal type; callers consume it via the port.ScheduleManager interface, and the *Service embeds + delegates to it. The unexported type keeps the schedule surface from leaking into the server adapter's public API.
func NewScheduleManager(cfg ScheduleManagerConfig) *scheduleManager {
	schedStore := cfg.ScheduleStore
	if schedStore == nil {
		schedStore = scheduleStoreFrom(cfg.Store)
	}
	if schedStore == nil {
		// No explicit override AND no accessor-discovered store (the in-memory
		// default) yields the honest absent manager — nil, matching the
		// capabilities Scheduling=false gate. NEVER a stub.
		return nil
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	m := &scheduleManager{
		store:             cfg.Store,
		schedStore:        schedStore,
		now:               now,
		diag:              cfg.Diagnostics,
		inventory:         cfg.ModelInventory,
		models:            cfg.Models,
		ownershipEnforced: cfg.OwnershipEnforced,
	}
	// A standalone-constructed manager (no Models pointer) seeds an empty
	// inventory so selector validation reads *models.Load() safely and admits
	// only the empty selector — byte-identical to a deployment with an empty
	// inventory. The Service passes its own pointer (seeded at NewService), so
	// this branch is the standalone/test path only.
	if m.models == nil {
		empty := []*mecatlv1.ModelInfo{}
		var p atomic.Pointer[[]*mecatlv1.ModelInfo]
		p.Store(&empty)
		m.models = &p
	}
	return m
}

// setModelsPointer late-binds the shared model-inventory pointer (the
// model-inventory is a late-bound atomic field, NOT a construction input —
// the manager is resolvable before buildEngine; the pointer is created at
// NewService when the Service seeds its own atomic from cfg.Models). The
// Service calls this when it adopts a pre-built manager (cfg.ScheduleManager)
// so the manager reads the SAME atomic SetModels swaps — no second copy, so a
// live-catalog refresh reflects on the next create. Safe to call before serving
// starts (composition constructs the manager + the Service back-to-back, both
// before Start); the pointer is read lock-free on every selector validation.
func (m *scheduleManager) setModelsPointer(p *atomic.Pointer[[]*mecatlv1.ModelInfo]) {
	m.models = p
}

// setPlacementForCreate attaches the Service-owned placement authority to the
// manager after Service construction.
func (m *scheduleManager) setPlacementForCreate(fn func(context.Context, session.EnvironmentRef, session.SessionID, SessionProfile) (schedulePlacement, error)) {
	m.placementForCreate = fn
}

func (m *scheduleManager) setPlacementDeleter(fn func(context.Context, session.EnvironmentRef, string) (bool, error)) {
	m.deletePlacement = fn
}

// scheduleStore returns the manager's ScheduleStore (the explicit override
// when ScheduleManagerConfig.ScheduleStore was set, else the
// scheduleStoreProvider accessor result). It is the read the Service's
// capabilities() Scheduling gate + the delegating schedule verbs use — kept
// here so the Service does not self-discover the store (it consumes the
// manager). Always non-nil on a constructed manager (the constructor returns
// nil otherwise).
func (m *scheduleManager) scheduleStore() port.ScheduleStore {
	return m.schedStore
}

// scheduleOwnerlessNamespace is the reserved sentinel namespace segment
// ownerScheduleNamespace falls back to if it is ever reached with enforcement
// on but no verified principal on ctx. Review finding 4 (issue #368) found
// that reachable from every public verb: a missing principal silently mapped
// into this SHARED bucket rather than being rejected, so any unauthenticated
// call path could create/read/mutate any other unauthenticated caller's
// "ownerless" schedules. requireCaller now gates every public verb BEFORE this
// helper is reached, so the branch below is unreachable from any of the nine
// verbs + GetFire — it survives only as an internal fail-safe (never a panic,
// never a fabricated identity) in case a future caller forgets the gate.
const scheduleOwnerlessNamespace = "schedule/none\x00"

// requireCaller enforces fail-closed caller presence (review finding 4, issue
// #368): every public verb calls this FIRST. It returns true when ownership
// enforcement is off (the byte-identical unenforced path — a nil principal is
// normal there) or when ctx carries a verified principal; it returns false
// ONLY when enforcement is on and ctx carries no principal, which the caller
// must map to an absence-shaped not-found (read/mutate verbs) or a generic
// refusal (create) — never fall through to ownerScheduleNamespace's shared
// scheduleOwnerlessNamespace bucket, which any other unauthenticated caller
// could also reach.
func (m *scheduleManager) requireCaller(ctx context.Context) bool {
	return !m.ownershipEnforced || session.PrincipalFromContext(ctx) != nil
}

// ownerScheduleNamespace derives the store-facing key namespace a schedule
// name is scoped into (issue #368): a digest of the
// verified caller's (Issuer, Subject) pair, mirroring
// memory.CallerStore.scoped's owner-digest scheme. It returns "" when the
// manager was constructed without ownership enforcement (no verifier wired) —
// the BYTE-IDENTICAL flat-namespace path required by AC6.4. Every caller of
// this helper is a public verb that has ALREADY passed requireCaller, so the
// nil-principal branch below is unreachable in practice; it stays as a
// fail-safe (never a fabricated identity) rather than a panic.
func (m *scheduleManager) ownerScheduleNamespace(ctx context.Context) string {
	if !m.ownershipEnforced {
		return ""
	}
	principal := session.PrincipalFromContext(ctx)
	if principal == nil {
		return scheduleOwnerlessNamespace
	}
	digest := sha256.Sum256([]byte(principal.Issuer + "\x00" + principal.Subject))
	return fmt.Sprintf("schedule/%x\x00", digest[:])
}

// physicalScheduleName maps a caller-visible literal schedule name to the
// store-facing physical key: the owner namespace (see ownerScheduleNamespace)
// prepended to name. port.ScheduleStore keeps seeing an opaque name string —
// it does not change, and neither does either backend (redisstore/jsonlstore);
// only this manager decides which physical string that opaque name is. Two
// different owners' schedules of the identical literal name land under
// different physical keys and therefore never collide (AC6.1), while a
// same-owner reuse of a name always maps to the SAME physical key (AC6.2).
func (m *scheduleManager) physicalScheduleName(ctx context.Context, name string) string {
	return m.ownerScheduleNamespace(ctx) + name
}

// storedForm returns sched, a schedule read under its literal name, as the
// store holds it: a copy whose Spec.Name is the physical store key.
func (m *scheduleManager) storedForm(ctx context.Context, sched port.Schedule) port.Schedule {
	sched.Spec.Name = m.physicalScheduleName(ctx, sched.Spec.Name)
	return sched
}

const invalidSchedulePresentation = "invalid-schedule"

// PresentScheduleName projects the caller-visible name from an authoritative
// stored schedule. Ownerless records carry literal names byte-for-byte. Owned
// records carry an owner-qualified physical key, which is stripped only when it
// matches the exact namespace derived from the stored owner. Arbitrary strings
// never acquire physical-key provenance from their grammar alone.
func PresentScheduleName(sched port.Schedule) string {
	name := sched.Spec.Name
	owner := sched.Spec.Owner
	if owner == nil {
		return name
	}
	if owner.Issuer == "" || owner.Subject == "" || strings.ContainsRune(owner.Issuer, '\x00') || strings.ContainsRune(owner.Subject, '\x00') {
		return invalidSchedulePresentation
	}
	digest := sha256.Sum256([]byte(owner.Issuer + "\x00" + owner.Subject))
	prefix := fmt.Sprintf("schedule/%x\x00", digest[:])
	literal, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return invalidSchedulePresentation
	}
	return literal
}

// scheduleNotFoundErr normalizes a ScheduleStore not-found error to name the
// caller-visible LITERAL schedule name. The store has no notion of
// literal-vs-physical — it echoes back whatever key it was given verbatim
// (e.g. redisstore's `%w: %q` on the physical key) — so an unwrapped
// not-found error leaks the owner-namespace hash embedded in the physical
// key to the client. Every call site that resolves a schedule by name (Load,
// SetEnabled, ListFires, FireNow) must normalize through this before
// returning the error to a caller.
func scheduleNotFoundErr(err error, literalName string) error {
	if errors.Is(err, port.ErrScheduleNotFound) {
		return fmt.Errorf("%w: %q", port.ErrScheduleNotFound, literalName)
	}
	return err
}

// fireNotFoundErr is the absence-shaped error for a fire lookup. A fire's
// stored parent key is physical and must never appear in a caller-visible error.
func fireNotFoundErr(fireID string) error {
	return fmt.Errorf("%w: %q", port.ErrScheduleNotFound, fireID)
}

// CreateSchedule is the create-seam for a schedule: it validates the spec
// fail-closed, applies the intended defaults (via applyScheduleDefaults — the
// SHARED helper UpdateSchedule also calls, so a PUT omitting singleton does not
// silently disable the guard), computes the first NextFireAt (cron via cronparse;
// one-shot is the OneShot instant), enforces the Mutating/Mode invariant (a
// read-leaning schedule — Mutating=false — must run in plan mode, never a
// write-capable posture), and Saves the schedule. It returns the saved
// schedule.
//
//nolint:gocyclo // Creation intentionally keeps validation, placement resolution, ownership, and atomic publication in one transaction.
func (m *scheduleManager) CreateSchedule(ctx context.Context, spec port.ScheduleSpec) (_ port.Schedule, retErr error) {
	if !m.requireCaller(ctx) {
		return port.Schedule{}, fmt.Errorf("%w: unable to create schedule", ErrInvalidArgument)
	}
	now := m.now()
	cronNextFire, originOwner, originRef, err := m.validateScheduleSpec(ctx, spec, now)
	if err != nil {
		return port.Schedule{}, err
	}
	literalName := spec.Name
	physicalName := m.physicalScheduleName(ctx, literalName)
	// Reject an existing name before provisioning a schedule-owned placement.
	// The atomic Create below remains the race fence.
	if _, loadErr := m.schedStore.Load(ctx, physicalName); loadErr == nil {
		return port.Schedule{}, fmt.Errorf("%w: a schedule named %q already exists", ErrInvalidArgument, literalName)
	} else if !errors.Is(loadErr, port.ErrScheduleNotFound) {
		return port.Schedule{}, loadErr
	}
	if spec.OriginSessionID != "" && SessionProfile(spec.Profile) != ProfileNoFS {
		if spec.EnvironmentRef.Valid() && spec.EnvironmentRef != originRef {
			return port.Schedule{}, fmt.Errorf("%w: schedule placement does not match its origin session", ErrInvalidArgument)
		}
		spec.EnvironmentRef = originRef
	} else if spec.OriginSessionID == "" && spec.EnvironmentRef.Valid() && m.placementForCreate != nil {
		return port.Schedule{}, fmt.Errorf("%w: public schedule creation cannot supply an exact placement", ErrInvalidArgument)
	}
	var placement schedulePlacement
	if m.placementForCreate != nil {
		placement, err = m.placementForCreate(ctx, spec.EnvironmentRef, spec.OriginSessionID, SessionProfile(spec.Profile))
		if err != nil {
			return port.Schedule{}, err
		}
		spec.EnvironmentRef, spec.PlacementScope, spec.Profile = placement.ref, placement.scope, string(placement.profile)
		spec.PlacementOwned = placement.owned && spec.OriginSessionID == "" && placement.profile != ProfileNoFS
	}
	released := false
	releasePlacement := func() error {
		if released || placement.release == nil {
			released = true
			return nil
		}
		released = true
		if err := placement.release(); err != nil {
			return fmt.Errorf("release schedule placement: %w", ErrPlacementUnavailable)
		}
		return nil
	}
	defer func() {
		releaseErr := releasePlacement()
		if releaseErr != nil && m.diag != nil {
			m.diag.Log(context.WithoutCancel(ctx), port.LevelWarn, "schedule placement release incomplete", "schedule", literalName)
		}
		retErr = errors.Join(retErr, releaseErr)
	}()
	rollbackPlacement := func() error {
		releaseErr := releasePlacement()
		var rollbackErr error
		if spec.PlacementOwned && placement.rollback != nil {
			if err := placement.rollback(context.WithoutCancel(ctx)); err != nil {
				rollbackErr = fmt.Errorf("rollback schedule placement: %w", ErrPlacementUnavailable)
			}
		}
		if (releaseErr != nil || rollbackErr != nil) && m.diag != nil {
			m.diag.Log(context.WithoutCancel(ctx), port.LevelWarn, "schedule placement rollback incomplete", "schedule", literalName)
		}
		return errors.Join(releaseErr, rollbackErr)
	}
	if !spec.EnvironmentRef.Valid() || spec.PlacementScope == "" {
		return port.Schedule{}, fmt.Errorf("%w: schedule placement was not resolved", ErrFailedPrecondition)
	}
	applyScheduleDefaults(&spec)
	// Capture the owner ONCE, here. A caller can never
	// name it in the request body (protoToScheduleSpec drops any inbound owner,
	// the same discipline that keeps an owner field off CreateSessionRequest) —
	// it is derived from the create SURFACE. The origin session's owner comes
	// from the load validateScheduleSpec ALREADY did, so a sweep deleting the
	// origin between the two reads cannot silently produce an ownerless schedule.
	spec.Owner = captureScheduleOwner(ctx, spec, originOwner)
	// A new schedule has no grant: only its owner's setup records one.
	spec.Setup = port.ScheduleSetup{}
	// Compute the first NextFireAt. A cron trigger's next fire was ALREADY
	// computed by validateScheduleSpec (it must parse the expression to
	// validate the grammar, so that parse is reused here rather than calling
	// cronparse.NextFire a second time for the same expression); a one-shot's
	// first fire is its OneShot instant (already validated as in the future).
	var nextFireAt time.Time
	switch spec.Trigger.Kind() {
	case port.TriggerCron:
		nextFireAt = cronNextFire
	case port.TriggerOneShot:
		nextFireAt = spec.Trigger.OneShot
	}
	spec.CreatedAt = now
	// Spec.Name is set to the PHYSICAL key only for the Save call below — the
	// store keys strictly by Spec.Name (Save "upserts by Spec.Name", no
	// separate key parameter), so the physical key must ride the field. It is
	// restored to the literal caller-visible name on the returned value below:
	// display/events/tool-result text/error messages downstream of Create
	// always see the literal name the caller supplied, never the physical key.
	spec.Name = physicalName
	sched := port.Schedule{
		Spec: spec,
		State: port.ScheduleState{
			NextFireAt: nextFireAt,
			Enabled:    true,
		},
	}
	// Create the record. When the backing store implements the OPTIONAL
	// ScheduleCreator seam (review finding 5, issue #368), the check-and-write
	// is ONE atomic backend operation: two concurrent creates of the same name
	// yield exactly one success and one ErrScheduleAlreadyExists, never a
	// silent overwrite. Ownership enforcement REQUIRES that capability; only
	// the ownerless compatibility path keeps a check-then-Save fallback.
	if creator, ok := m.schedStore.(port.ScheduleCreator); ok {
		if err := creator.Create(ctx, sched); err != nil {
			cleanupErr := rollbackPlacement()
			if errors.Is(err, port.ErrScheduleAlreadyExists) {
				return port.Schedule{}, errors.Join(fmt.Errorf("%w: a schedule named %q already exists", ErrInvalidArgument, literalName), cleanupErr)
			}
			return port.Schedule{}, errors.Join(err, cleanupErr)
		}
	} else {
		// ScheduleCreator is optional for ownerless compatibility, but ownership
		// enforcement may never fall back to check-then-upsert: a concurrent
		// creator could otherwise overwrite another caller's schedule.
		if m.ownershipEnforced {
			cleanupErr := rollbackPlacement()
			return port.Schedule{}, errors.Join(fmt.Errorf("%w: ownership enforcement requires a schedule store with atomic create capability", ErrFailedPrecondition), cleanupErr)
		}
		if err := m.schedStore.Save(ctx, sched); err != nil {
			return port.Schedule{}, errors.Join(err, rollbackPlacement())
		}
	}
	sched.Spec.Name = literalName
	return sched, nil
}

// applyScheduleDefaults applies the intended create-seam defaults to a spec:
// Singleton defaults to true (overlapping fires of the same schedule are
// suppressed); Misfire defaults to MisfireFireOnceNow (the zero value — a
// missed slot fires once on catch-up — so no code is needed for it). A bare
// bool has no "set" marker, so a false Singleton is always replaced with the
// conservative default (true). It is the SHARED helper both CreateSchedule and
// UpdateSchedule call so a PUT omitting singleton does not silently disable the
// guard.
func applyScheduleDefaults(spec *port.ScheduleSpec) {
	if !spec.Singleton && !scheduleSingletonExplicit(*spec) {
		// The bare bool has no "set" marker, so "unset" and "explicitly false"
		// are indistinguishable: false is ALWAYS overridden to the conservative
		// default (true). A caller cannot disable the singleton guard until a
		// wire field (a *bool or sentinel) carries an explicit override.
		spec.Singleton = true
	}
	// OneShotRetry default: when OneShotRetry is true and OneShotMaxRetries is 0
	// (off), apply a default of 3 (the documented create-seam default). A caller
	// that wants a different budget sets it explicitly. One-shot-only (the
	// validateScheduleSpec gate above already rejected a cron with OneShotRetry).
	if spec.OneShotRetry && spec.OneShotMaxRetries == 0 {
		spec.OneShotMaxRetries = defaultOneShotMaxRetries
	}
}

// defaultOneShotMaxRetries is the create-seam default applied when OneShotRetry
// is true and OneShotMaxRetries is 0 (the "set a sensible default" convention — a
// bare int has no "set" marker, so 0 is treated as "unset" on the opt-in path).
const defaultOneShotMaxRetries = 3

// scheduleSingletonExplicit reports whether the caller explicitly set the
// Singleton field. A bare bool has no "set" marker, so v1 treats false as
// "unset" and applies the intended default (true). This stub exists so a future
// wire field (a *bool or a sentinel) can carry explicit-override semantics
// without reworking the create-seam — it always returns false (the
// default is always applied when Singleton is false).
func scheduleSingletonExplicit(_ port.ScheduleSpec) bool { return false }

// validateScheduleSpec validates the trigger XOR, the cron grammar (via
// cronparse), the one-shot future invariant, the Mutating/Mode invariant, the
// provider+model selector, and the scheduler cadence floor. It is fail-closed:
// a bad spec is rejected, never silently saved as a never-fires schedule. For
// a cron trigger it ALSO returns the first NextFireAt computed by the SAME
// cronparse.NextFire call that validates the grammar — the parse is inherently
// required to validate a cron expression, so the caller (CreateSchedule)
// reuses this return value instead of parsing the identical expression a
// second time. For a one-shot trigger, or on any validation error, it returns
// the zero time (the caller already knows a one-shot's first fire is its own
// OneShot instant).
//
// It is a manager METHOD: the selector validation resolves against
// the projected selectable-model inventory (the same provider+model pairs
// ListModels advertises) and the cadence floor against the composition-
// injected scheduler MinInterval — two deployment-level inputs the spec alone
// cannot carry.
// validateScheduleProfile accepts the two public attenuation profiles. Exact
// placement is resolved separately and is never accepted from the public wire.
func (*scheduleManager) validateScheduleProfile(spec port.ScheduleSpec) error {
	switch SessionProfile(spec.Profile) {
	case ProfileDefault, ProfileNoFS:
		return nil
	default:
		return fmt.Errorf("%w: unknown schedule profile %q (supported: \"\" (default) and %q)", ErrInvalidArgument, spec.Profile, ProfileNoFS)
	}
}

func (m *scheduleManager) validateScheduleSpec(ctx context.Context, spec port.ScheduleSpec, now time.Time) (time.Time, *session.Principal, session.EnvironmentRef, error) {
	fail := func(err error) (time.Time, *session.Principal, session.EnvironmentRef, error) {
		return time.Time{}, nil, session.EnvironmentRef{}, err
	}
	if spec.Name == "" {
		return fail(fmt.Errorf("%w: schedule name is required", ErrInvalidArgument))
	}
	if spec.Prompt == "" && len(spec.Parts) == 0 {
		return fail(fmt.Errorf("%w: prompt or parts is required", ErrInvalidArgument))
	}
	if err := session.ValidateMediaParts(spec.Parts); err != nil {
		return fail(fmt.Errorf("%w: %v", ErrInvalidArgument, err))
	}
	if err := spec.Trigger.Validate(); err != nil {
		return fail(fmt.Errorf("%w: %v", ErrInvalidArgument, err))
	}
	originOwner, originRef, err := m.validateScheduleOrigin(ctx, spec)
	if err != nil {
		return fail(err)
	}
	if spec.OneShotRetry && spec.Trigger.Kind() != port.TriggerOneShot {
		return fail(fmt.Errorf("%w: one_shot_retry is one-shot-only (a cron self-heals via misfire — no retry budget)", ErrInvalidArgument))
	}
	if spec.OneShotMaxRetries < 0 {
		return fail(fmt.Errorf("%w: one_shot_max_retries must be >= 0 (got %d)", ErrInvalidArgument, spec.OneShotMaxRetries))
	}
	mode := spec.Mode
	if mode == "" {
		mode = session.ModeDefault
	}
	if !spec.Mutating && mode != session.ModePlan {
		return fail(fmt.Errorf("%w: a non-mutating schedule must use plan mode (got %q)", ErrInvalidArgument, mode))
	}
	if err := m.validateScheduleProfile(spec); err != nil {
		return fail(err)
	}
	if err := m.validateScheduleSelector(spec.Selector); err != nil {
		return fail(err)
	}
	switch spec.Trigger.Kind() {
	case port.TriggerOneShot:
		if !spec.Trigger.OneShot.After(now) {
			return fail(fmt.Errorf("%w: one-shot trigger time must be in the future", ErrInvalidArgument))
		}
	case port.TriggerCron:
		next, cronErr := m.validateCronTrigger(spec, now)
		return next, originOwner, originRef, cronErr
	}
	return time.Time{}, originOwner, originRef, nil
}

// validateCronTrigger validates the cron arm of the trigger switch: the
// grammar (fail-closed via cronparse.NextFire — a bad expression is rejected
// here so a schedule with a bad cron is never saved) and the cadence floor.
// It returns the first NextFireAt computed by the SAME cronparse.NextFire call
// that validates the grammar — the parse is inherently required to validate
// a cron expression, so the caller (validateScheduleSpec) reuses this return
// value instead of parsing the identical expression a second time.
func (m *scheduleManager) validateCronTrigger(spec port.ScheduleSpec, now time.Time) (time.Time, error) {
	loc := cronparse.LoadLocation(spec.Timezone)
	next, err := cronparse.NextFire(spec.Trigger.Cron, now, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid cron expression %q: %v", ErrInvalidArgument, spec.Trigger.Cron, err)
	}
	// The cadence floor (SchedulerMinInterval): two consecutive computed fires are the schedule's true
	// cadence, so a fixed-field cron that fires multiple times within one
	// minute (e.g. "*/30 * * * * *" has no seconds field, but "* * * * *"
	// fires every 60s) is measured honestly. A cadence tighter than the
	// floor is rejected fail-closed. A one-shot has no cadence and never
	// reaches this check.
	if floor := m.scheduleMinInterval(); floor > 0 {
		after, err := cronparse.NextFire(spec.Trigger.Cron, next, loc)
		if err != nil {
			return time.Time{}, fmt.Errorf("%w: invalid cron expression %q: %v", ErrInvalidArgument, spec.Trigger.Cron, err)
		}
		if cadence := after.Sub(next); cadence < floor {
			return time.Time{}, fmt.Errorf("%w: schedule cadence %v is tighter than the configured minimum interval %v (--scheduler-min-interval)", ErrInvalidArgument, cadence, floor)
		}
	}
	return next, nil
}

// captureScheduleOwner resolves the owner a schedule is created with,
// by CREATE SURFACE:
//
//   - the Schedule-TOOL path runs inside a session, and the spec arrives with
//     OriginSessionID already stamped (startRun binds the executing
//     session id onto the run context, and the tool reads it there when it
//     builds the spec) — so the owner is that EXECUTING session's owner. The
//     tool's caller context belongs to whoever prompted the run, which is not
//     necessarily the session's owner, so the session wins.
//   - an OUT-OF-BAND create (REST/CLI: no origin session) reads the verified
//     principal riding the context.
//
// It NEVER fabricates one: an ownerless origin session and an unauthenticated
// out-of-band create both yield nil.
//
// originOwner is the owner read off the load validateScheduleOrigin ALREADY did
// (nil for an ownerless or absent origin). It is threaded in rather than re-read
// here: a childgc sweep landing between the two reads would turn a validated,
// owned create into a silently OWNERLESS schedule — the exact deletion hazard
// the one-time owner capture exists for.
func captureScheduleOwner(ctx context.Context, spec port.ScheduleSpec, originOwner *session.Principal) *session.Principal {
	if spec.OriginSessionID == "" {
		return session.PrincipalFromContext(ctx)
	}
	return originOwner.Clone()
}

// validateScheduleOrigin rejects (fail-closed) a non-empty OriginSessionID that
// names a session not in the held store. An empty OriginSessionID is always
// valid (delivery is OFF). This is extracted from validateScheduleSpec to keep the
// cyclomatic complexity below the gocyclo threshold of 20.
//
// It also RETURNS the validated session's owner (nil when there is no origin, or
// the origin is ownerless), so the create-seam captures the owner from THIS load
// instead of re-reading a session a concurrent sweep may already have deleted.
func (m *scheduleManager) validateScheduleOrigin(ctx context.Context, spec port.ScheduleSpec) (*session.Principal, session.EnvironmentRef, error) {
	if spec.OriginSessionID == "" {
		return nil, session.EnvironmentRef{}, nil
	}
	origin, lerr := m.store.Load(ctx, spec.OriginSessionID)
	if lerr != nil {
		return nil, session.EnvironmentRef{}, errOriginSessionMustExist(spec.OriginSessionID)
	}
	if origin == nil {
		return nil, session.EnvironmentRef{}, errOriginSessionMustExist(spec.OriginSessionID)
	}
	// Under ownership enforcement, the origin's owner must match the verified
	// caller (review finding 1, issue #368): a schedule's delivery path
	// (deliverFireResult/deliverFireStarted, internal/app) drives its fire's
	// content into OriginSessionID trusting spec.Owner — without this check a
	// caller who merely KNOWS another caller's session id could name it as the
	// origin and have every fire enqueue content into that foreign session.
	// requireCaller (checked by every public verb before this validation runs)
	// guarantees the ctx principal is non-nil here under enforcement, so the
	// nil-safe SameIdentity comparison below is defense-in-depth, not the
	// load-bearing gate. An ownerless origin (Owner == nil) also fails this
	// check — under enforcement an ownerless session is invisible to every
	// caller (the same "ownerless resources are not adopted" rule GetSession
	// applies), so it can never be validly named as a delivery target either.
	//
	// The rejection uses the SAME "must reference an existing session" shape a
	// genuinely-missing origin produces: an existing-but-foreign origin and a
	// missing one must be indistinguishable, or the error itself becomes an
	// existence oracle for another caller's session id.
	if m.ownershipEnforced {
		caller := session.PrincipalFromContext(ctx)
		if origin.Owner == nil || !origin.Owner.SameIdentity(caller) {
			return nil, session.EnvironmentRef{}, errOriginSessionMustExist(spec.OriginSessionID)
		}
	}
	return origin.Owner.Clone(), origin.EnvironmentRef, nil
}

// errOriginSessionMustExist is the ONE error constructor for a rejected
// OriginSessionID (review finding 1, issue #368): a genuinely-missing session
// and an existing-but-foreign-owned one under enforcement must produce the
// BYTE-IDENTICAL message for the same id — no store-internal detail
// (backend-specific "not found" text, or any other trailing wrap) may leak,
// or the message itself becomes an existence/ownership oracle for another
// caller's session id.
func errOriginSessionMustExist(id session.SessionID) error {
	return fmt.Errorf("%w: origin_session_id %q must reference an existing session", ErrInvalidArgument, id)
}

// validateScheduleSelector rejects (fail-closed) a non-empty
// ScheduleProviderSelector that names a provider+model pair the deployment
// does not serve, per the projected selectable-model inventory (the same
// composition-computed snapshot ListModels reads; atomically swapped by
// SetModels when the live catalog refresh lands). An empty selector — the
// deployment default — is always valid, as is any pair the inventory
// advertises. A deployment with an EMPTY inventory (a store-only/no-provider
// child service) admits only the empty selector: a fire there can only ever
// run on the default, so a pinned selector could never resolve.
func (m *scheduleManager) validateScheduleSelector(sel port.ScheduleProviderSelector) error {
	if sel.ProviderID == "" && sel.ModelID == "" {
		return nil
	}
	var models []*mecatlv1.ModelInfo
	if m.inventory != nil {
		models = m.inventory.CurrentModelSnapshot().Models
	} else if p := m.models.Load(); p != nil {
		models = *p
	}
	for _, mod := range models {
		if mod.GetProviderId() == sel.ProviderID && mod.GetId() == sel.ModelID {
			return nil
		}
	}
	return fmt.Errorf("%w: unknown provider+model selector %q/%q (not in the deployment's configured model inventory; an empty selector uses the deployment default)", ErrInvalidArgument, sel.ProviderID, sel.ModelID)
}

// scheduleMinInterval returns the scheduler cadence floor composition injected
// via SetScheduleMinInterval (0 = no floor — the byte-identical pre-floor
// posture). It is independent of the tick loop: the floor guards the
// create-seam whether or not a scheduler is wired (a --no-scheduler deployment
// still manages schedules manually through this seam).
func (m *scheduleManager) scheduleMinInterval() time.Duration {
	return time.Duration(m.scheduleMinIntervalNanos.Load())
}

// GetSchedule loads a schedule by name, resolved against THIS context's
// owner-namespaced physical key (issue #368). The returned Spec.Name is
// restored to the caller-supplied literal name — never the physical key.
func (m *scheduleManager) GetSchedule(ctx context.Context, name string) (port.Schedule, error) {
	if !m.requireCaller(ctx) {
		return port.Schedule{}, scheduleNotFoundErr(port.ErrScheduleNotFound, name)
	}
	sched, err := m.schedStore.Load(ctx, m.physicalScheduleName(ctx, name))
	if err != nil {
		return port.Schedule{}, scheduleNotFoundErr(err, name)
	}
	sched.Spec.Name = name
	return sched, nil
}

// ListSchedules returns the schedules visible to this context. With ownership
// enforcement enabled it filters before exposing any schedule metadata; the
// ScheduleQuery tool consumes this manager directly rather than the Service.
func (m *scheduleManager) ListSchedules(ctx context.Context) ([]port.Schedule, error) {
	if !m.requireCaller(ctx) {
		// Absence-shaped: a caller-less enumeration under enforcement sees no
		// schedules (the same result the identity filter below would already
		// produce for a nil caller — see requireCaller's doc for why this
		// branch is not the only place that fails closed).
		return []port.Schedule{}, nil
	}
	scheds, err := m.schedStore.List(ctx)
	if err != nil {
		return nil, err
	}
	if !m.ownershipEnforced {
		return scheds, nil
	}

	caller := session.PrincipalFromContext(ctx)
	ns := m.ownerScheduleNamespace(ctx)
	out := make([]port.Schedule, 0, len(scheds))
	for _, sched := range scheds {
		if sched.Spec.Owner == nil || !sched.Spec.Owner.SameIdentity(caller) {
			continue
		}
		literal, ok := strings.CutPrefix(sched.Spec.Name, ns)
		if !ok {
			continue
		}
		sched.Spec.Name = literal
		out = append(out, sched)
	}
	return out, nil
}

// lockSchedule serializes writes to the record stored under physicalName: an
// update, a delete, a setup and a revoke of one schedule run one after the
// other within a process, so none of them saves a copy of the record that
// another has already changed or removed. It returns the unlock func. Across
// replicas the last writer still wins, as it already did for updates; mecak8s
// runs one replica whenever the identity broker is on (the chart enforces it in
// deploy/helm/mecak8s/values.schema.json), which is when setup exists.
//
// keyedMutex is keyed by session ID; it is reused here because a schedule's
// physical name is only a string key to it, and a second lock type would add
// nothing.
func (m *scheduleManager) lockSchedule(physicalName string) func() {
	return m.writeMu.lock(session.SessionID(physicalName))
}

// UpdateSchedule re-validates the spec (the same create-seam validation) and
// overwrites the Spec half while PRESERVING the State half (firing progress). It
// Loads the existing schedule, validates the new spec, and Saves with the
// existing State.
func (m *scheduleManager) UpdateSchedule(ctx context.Context, spec port.ScheduleSpec) (port.Schedule, error) {
	return m.updateSchedule(ctx, spec, "")
}

// updateSchedule is UpdateSchedule, refused with ErrScheduleChanged when
// expectedVersion is set and the stored spec is no longer that version
// (scheduleVersion). The check and the save happen under the schedule's
// lock, so of two updates naming the same version exactly one is saved.
func (m *scheduleManager) updateSchedule(ctx context.Context, spec port.ScheduleSpec, expectedVersion string) (port.Schedule, error) {
	if !m.requireCaller(ctx) {
		return port.Schedule{}, scheduleNotFoundErr(port.ErrScheduleNotFound, spec.Name)
	}
	now := m.now()
	literalName := spec.Name
	physicalName := m.physicalScheduleName(ctx, literalName)
	defer m.lockSchedule(physicalName)()
	existing, err := m.schedStore.Load(ctx, physicalName)
	if err != nil {
		return port.Schedule{}, scheduleNotFoundErr(err, literalName)
	}
	if err := updateRefusal(existing, spec, literalName, expectedVersion); err != nil {
		return port.Schedule{}, err
	}
	// Preserve the existing State (firing progress) AND the creation timestamp —
	// only the operator-authored Spec fields change on an Update. CreatedAt is a
	// store-side timestamp, never operator-authored, so it must not be clobbered
	// to the zero value (which the reconcile update path would otherwise do on
	// every restart, destroying the audit trail).
	spec.CreatedAt = existing.Spec.CreatedAt
	// The owner is WRITE-ONCE: an Update carries the
	// captured owner forward verbatim, so editing a schedule can never re-own it
	// to the updating caller.
	spec.Owner = existing.Spec.Owner
	spec.OriginSessionID = existing.Spec.OriginSessionID
	spec.EnvironmentRef = existing.Spec.EnvironmentRef
	spec.PlacementScope = existing.Spec.PlacementScope
	spec.PlacementOwned = existing.Spec.PlacementOwned
	spec.Profile = existing.Spec.Profile
	// The setup record is the host's, never the caller's: an update carries
	// the stored record forward whole, whatever it changes. A schedule that
	// changed in a field the setup's digest covers still reads as needing
	// setup, because status and a run's open compare the digest again; the
	// record stays so that "set up, then changed or lost" can be told from
	// "never set up".
	spec.Setup = existing.Spec.Setup
	// The computed cron next-fire is not needed here (Update preserves the
	// existing State, including NextFireAt). Origin existence is a create-time
	// check: retention may legitimately sweep the origin while its schedule lives.
	validationSpec := spec
	validationSpec.OriginSessionID = ""
	if _, _, _, err := m.validateScheduleSpec(ctx, validationSpec, now); err != nil {
		return port.Schedule{}, err
	}
	applyScheduleDefaults(&spec)
	// See CreateSchedule: Spec.Name carries the physical key only across the
	// Save call (the store keys strictly by Spec.Name); it is restored to the
	// literal name on the returned value below.
	spec.Name = physicalName
	updated := port.Schedule{Spec: spec, State: existing.State}
	if err := m.schedStore.Save(ctx, updated); err != nil {
		return port.Schedule{}, err
	}
	updated.Spec.Name = literalName
	return updated, nil
}

// updateRefusal is why an update of existing, the schedule stored under
// literalName, to spec is refused, or nil: a pending deletion, a stored spec
// that is no longer expectedVersion when that is set, or a change to its
// placement or owner, which are immutable.
func updateRefusal(existing port.Schedule, spec port.ScheduleSpec, literalName, expectedVersion string) error {
	if existing.State.DeletionID != "" {
		return fmt.Errorf("%w: schedule deletion is pending", ErrFailedPrecondition)
	}
	if expectedVersion != "" {
		read := existing.Spec
		read.Name = literalName
		if scheduleVersion(read) != expectedVersion {
			return fmt.Errorf("%w: read it again before editing it", ErrScheduleChanged)
		}
	}
	if spec.EnvironmentRef.Valid() && spec.EnvironmentRef != existing.Spec.EnvironmentRef ||
		spec.PlacementScope != "" && spec.PlacementScope != existing.Spec.PlacementScope ||
		spec.OriginSessionID != "" && spec.OriginSessionID != existing.Spec.OriginSessionID ||
		spec.Profile != "" && spec.Profile != existing.Spec.Profile ||
		spec.PlacementOwned && !existing.Spec.PlacementOwned ||
		spec.Owner != nil && (existing.Spec.Owner == nil || !spec.Owner.SameIdentity(existing.Spec.Owner)) {
		return fmt.Errorf("%w: schedule placement and ownership are immutable", ErrInvalidArgument)
	}
	return nil
}

// recordScheduleSetup records setup on the schedule stored under
// physicalName, if it is still the one created at createdAt: a schedule
// deleted, or created again under its name, while it was set up gets no
// record. It fails while a deletion is pending, and, for a setup rather than a
// revocation, when the schedule's digest is no longer the one set up.
func (m *scheduleManager) recordScheduleSetup(ctx context.Context, physicalName string, createdAt time.Time, setup port.ScheduleSetup) error {
	defer m.lockSchedule(physicalName)()
	sched, err := m.schedStore.Load(ctx, physicalName)
	if err != nil {
		return err
	}
	if !sched.Spec.CreatedAt.Equal(createdAt) {
		return fmt.Errorf("%w: the schedule was created again during its setup", port.ErrScheduleNotFound)
	}
	if sched.State.DeletionID != "" {
		return fmt.Errorf("%w: schedule deletion is pending", ErrFailedPrecondition)
	}
	// A setup carries the digest of the schedule the owner reviewed. If an
	// edit landed since, recording it would present the new fields as set up.
	// A revocation has no digest and always records.
	if setup.Digest != "" {
		current, err := scheduleDigest(sched.Spec, setup.DigestVersion)
		if err != nil || current.Value != setup.Digest {
			return fmt.Errorf("%w: the schedule changed during its setup; set it up again", ErrFailedPrecondition)
		}
	}
	sched.Spec.Setup = setup
	return m.schedStore.Save(ctx, sched)
}

// setGrantRevoker installs the hook that ends a deleted schedule's grants at
// the identity broker; see scheduleManager.revokeGrant. Call it before the
// manager serves requests.
func (m *scheduleManager) setGrantRevoker(f func(ctx context.Context, scheduleID string, deleted bool) error) {
	m.revokeGrant = f
}

// setSetupStatusReader installs the reader ScheduleSetupStatus uses; see
// scheduleManager.setupStatus. Call it before the manager serves requests.
func (m *scheduleManager) setSetupStatusReader(f func(ctx context.Context, sched port.Schedule) *ScheduleSetupStatus) {
	m.setupStatus = f
}

// ScheduleSetupStatus implements port.ScheduleSetupReader for the Schedule
// tool: the setup status of the caller's schedule name, as a schedule read
// reports it. available is false where schedule setup is unavailable (no
// identity broker, or schedule grants turned off).
func (m *scheduleManager) ScheduleSetupStatus(ctx context.Context, name string) (port.ScheduleSetupStatus, bool, error) {
	if m.setupStatus == nil {
		return port.ScheduleSetupStatus{}, false, nil
	}
	sched, err := m.GetSchedule(ctx, name)
	if err != nil {
		return port.ScheduleSetupStatus{}, false, err
	}
	status := m.setupStatus(ctx, sched)
	if status == nil {
		return port.ScheduleSetupStatus{}, false, nil
	}
	return port.ScheduleSetupStatus{State: status.State, Digest: status.Digest}, true, nil
}

// revokeBeforeDelete ends the grants of the schedule stored as record, ahead of
// its removal. It is one short broker call, so it is bounded. It returns the ID
// the schedule is known by at the broker, or "" when there is no broker.
func (m *scheduleManager) revokeBeforeDelete(ctx context.Context, record port.Schedule) (string, error) {
	if m.revokeGrant == nil {
		return "", nil
	}
	id := storedScheduleGrantID(record)
	ctx, cancel := context.WithTimeout(ctx, engineCloseTimeout)
	defer cancel()
	if err := m.revokeGrant(ctx, id, false); err != nil {
		return "", err
	}
	return id, nil
}

// DeleteSchedule directly deletes non-owned records for compatibility. Owned
// placements use a durable, atomic deleting marker: cleanup is retried against
// the exact persisted binding and completion conditionally removes only that
// marked incarnation.
//
// With an identity broker the schedule's grants are ended there first, before
// the record is removed, so a failed revoke leaves the record for the owner to
// delete again (for an owned placement the deleting marker is already written,
// and the delete resumes from it); and once more after the record is gone,
// which marks the schedule ended for good and is best effort.
func (m *scheduleManager) DeleteSchedule(ctx context.Context, name string) error {
	if !m.requireCaller(ctx) {
		return nil
	}
	physicalName := m.physicalScheduleName(ctx, name)
	deleting, deletions, grantID, err := m.beginScheduleDelete(ctx, physicalName, name)
	if err != nil {
		return err
	}
	if deletions == nil {
		m.revokeAfterDelete(ctx, grantID)
		return nil
	}
	// The placement cleanup calls out to a placement provider and can be slow,
	// so it runs after the schedule's lock is released. The revoke needs no
	// lock either: the deleting marker already keeps every other write out.
	if grantID, err = m.revokeBeforeDelete(ctx, deleting); err != nil {
		return err
	}
	// FireCount is incremented atomically by Claim/ClaimNow before a fire can
	// publish its session. Once any claim succeeded, the placement belongs to the
	// historical (and potentially resumable) fire-session lineage and schedule
	// deletion must preserve it. The BeginDelete return is the atomic handoff
	// record; consulting the earlier Load would race a concurrent claim.
	if deleting.State.FireCount == 0 {
		if deleting.Spec.EnvironmentRef.Kind == session.EnvKindNoFS || deleting.Spec.EnvironmentRef.Kind == session.EnvKindLocal || m.deletePlacement == nil {
			return fmt.Errorf("%w: owned schedule placement cleanup is unavailable", ErrFailedPrecondition)
		}
		if _, err := m.deletePlacement(ctx, deleting.Spec.EnvironmentRef, deleting.Spec.PlacementScope); err != nil {
			return fmt.Errorf("schedule placement cleanup pending; retry delete: %w", err)
		}
	}
	if err := deletions.CompleteDelete(ctx, physicalName, deleting.State.DeletionID); err != nil {
		return fmt.Errorf("schedule placement was cleaned but deletion completion is pending; retry delete: %w", err)
	}
	m.revokeAfterDelete(ctx, grantID)
	return nil
}

// revokeAfterDelete marks the deleted schedule id ended at the identity broker.
// It does nothing without a broker or for an empty id, and it reports no
// failure: the schedule is gone.
func (m *scheduleManager) revokeAfterDelete(ctx context.Context, id string) {
	if m.revokeGrant == nil || id == "" {
		return
	}
	_ = m.revokeGrant(ctx, id, true)
}

// beginScheduleDelete is the part of DeleteSchedule that holds the schedule's
// lock. A record without an owned placement has its grants revoked and is then
// deleted directly, or is already absent; it returns a nil deletion store, and
// the ID of the deleted schedule's grants when one was revoked. An owned
// placement is marked deleting and returned with the store that completes the
// deletion.
func (m *scheduleManager) beginScheduleDelete(ctx context.Context, physicalName, name string) (port.Schedule, port.ScheduleDeletionStore, string, error) {
	defer m.lockSchedule(physicalName)()
	sched, err := m.schedStore.Load(ctx, physicalName)
	if errors.Is(err, port.ErrScheduleNotFound) {
		return port.Schedule{}, nil, "", nil
	}
	if err != nil {
		return port.Schedule{}, nil, "", scheduleNotFoundErr(err, name)
	}
	// Use the idempotent direct-delete path for every borrowed,
	// host-local, no-FS, and legacy-ambiguous record.
	if !sched.Spec.PlacementOwned {
		id, err := m.revokeBeforeDelete(ctx, sched)
		if err != nil {
			return port.Schedule{}, nil, "", err
		}
		return port.Schedule{}, nil, id, m.schedStore.Delete(ctx, physicalName)
	}
	deletions, ok := m.schedStore.(port.ScheduleDeletionStore)
	if !ok {
		return port.Schedule{}, nil, "", fmt.Errorf("%w: schedule store lacks atomic owned-placement deletion", ErrFailedPrecondition)
	}
	deletionID, err := newScheduleDeletionID()
	if err != nil {
		return port.Schedule{}, nil, "", fmt.Errorf("begin schedule deletion: %w", err)
	}
	deleting, err := deletions.BeginDelete(ctx, physicalName, deletionID)
	if errors.Is(err, port.ErrScheduleActiveFire) {
		return port.Schedule{}, nil, "", fmt.Errorf("%w: schedule has an active fire; retry after recovery settles it", ErrFailedPrecondition)
	}
	if err != nil {
		return port.Schedule{}, nil, "", scheduleNotFoundErr(err, name)
	}
	if deleting.State.DeletionID == "" {
		return port.Schedule{}, nil, "", fmt.Errorf("%w: schedule store returned an unmarked deletion", ErrFailedPrecondition)
	}
	return deleting, deletions, "", nil
}

func newScheduleDeletionID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

// PauseSchedule disables a schedule (Enabled=false) without deleting it. It
// calls SetEnabled — the dedicated atomic flag update — because Save CANNOT
// mutate Enabled (Save preserves the existing State half on a Spec overwrite).
func (m *scheduleManager) PauseSchedule(ctx context.Context, name string) error {
	if !m.requireCaller(ctx) {
		return scheduleNotFoundErr(port.ErrScheduleNotFound, name)
	}
	err := m.schedStore.SetEnabled(ctx, m.physicalScheduleName(ctx, name), false)
	if errors.Is(err, port.ErrScheduleDeleting) {
		return fmt.Errorf("%w: schedule deletion is pending", ErrFailedPrecondition)
	}
	return scheduleNotFoundErr(err, name)
}

// ResumeSchedule re-enables a paused schedule (Enabled=true). It calls
// SetEnabled — see PauseSchedule's doc.
func (m *scheduleManager) ResumeSchedule(ctx context.Context, name string) error {
	if !m.requireCaller(ctx) {
		return scheduleNotFoundErr(port.ErrScheduleNotFound, name)
	}
	err := m.schedStore.SetEnabled(ctx, m.physicalScheduleName(ctx, name), true)
	if errors.Is(err, port.ErrScheduleDeleting) {
		return fmt.Errorf("%w: schedule deletion is pending", ErrFailedPrecondition)
	}
	return scheduleNotFoundErr(err, name)
}

// GetFire loads a fire record by id. With ownership enforcement enabled, it
// resolves the fire's stored physical parent key directly and authorizes that
// parent before translating the key for the caller-visible result.
func (m *scheduleManager) GetFire(ctx context.Context, fireID string) (port.ScheduleFire, error) {
	if !m.requireCaller(ctx) {
		return port.ScheduleFire{}, fireNotFoundErr(fireID)
	}
	fire, err := m.schedStore.LoadFire(ctx, fireID)
	if err != nil {
		return port.ScheduleFire{}, err
	}
	if !m.ownershipEnforced {
		return fire, nil
	}

	physicalName := fire.ScheduleName
	parent, err := m.schedStore.Load(ctx, physicalName)
	if err != nil {
		if errors.Is(err, port.ErrScheduleNotFound) {
			return port.ScheduleFire{}, fireNotFoundErr(fireID)
		}
		return port.ScheduleFire{}, err
	}
	caller := session.PrincipalFromContext(ctx)
	if parent.Spec.Owner == nil || !parent.Spec.Owner.SameIdentity(caller) {
		return port.ScheduleFire{}, fireNotFoundErr(fireID)
	}
	literal, ok := strings.CutPrefix(physicalName, m.ownerScheduleNamespace(ctx))
	if !ok {
		return port.ScheduleFire{}, fireNotFoundErr(fireID)
	}
	fire.ScheduleName = literal
	return fire, nil
}

// ListFires returns the fire records for a schedule, resolved against THIS
// context's physical key (see GetFire's doc on why fire records key by the
// physical name). Each returned record's ScheduleName is restored to the
// caller-supplied literal name.
func (m *scheduleManager) ListFires(ctx context.Context, scheduleName string) ([]port.ScheduleFire, error) {
	if !m.requireCaller(ctx) {
		return nil, scheduleNotFoundErr(port.ErrScheduleNotFound, scheduleName)
	}
	fires, err := m.schedStore.ListFires(ctx, m.physicalScheduleName(ctx, scheduleName))
	if err != nil {
		return nil, scheduleNotFoundErr(err, scheduleName)
	}
	for i := range fires {
		fires[i].ScheduleName = scheduleName
	}
	return fires, nil
}

// FireNow manually fires a schedule by name. It delegates to the scheduler's
// FireNow (if wired) and maps the engine/port sentinels the scheduler returns
// to the server sentinels. When no scheduler is wired it distinguishes the two possible
// causes: no ScheduleStore at all (ErrNoScheduleStore — Create/List etc. don't
// work either) vs a ScheduleStore present but no in-process scheduler driving
// it (ErrSchedulerNotRunning — the store works fine, there's just nothing to
// fire a manual request through).
func (m *scheduleManager) FireNow(ctx context.Context, name string) (port.ScheduleFire, error) {
	if !m.requireCaller(ctx) {
		return port.ScheduleFire{}, scheduleNotFoundErr(port.ErrScheduleNotFound, name)
	}
	sched := m.activeScheduler()
	if sched == nil {
		// The manager is only ever constructed with a non-nil schedStore, so
		// this branch is always ErrSchedulerNotRunning (store present, no tick
		// loop). The ErrNoScheduleStore arm is reachable only through the
		// Service's delegating wrapper when the manager is nil (a store with no
		// ScheduleStore — the Service returns ErrNoScheduleStore before
		// reaching here).
		return port.ScheduleFire{}, ErrSchedulerNotRunning
	}
	fire, err := sched.FireNow(ctx, m.physicalScheduleName(ctx, name), m.now())
	if err != nil {
		switch {
		case errors.Is(err, port.ErrFireNowDisabled):
			return port.ScheduleFire{}, fmt.Errorf("%w: %v", ErrScheduleDisabled, err)
		case errors.Is(err, port.ErrFireNowOverlap):
			return port.ScheduleFire{}, fmt.Errorf("%w: %v", ErrFireNowOverlap, err)
		case errors.Is(err, port.ErrFireNowExhausted):
			return port.ScheduleFire{}, fmt.Errorf("%w: %v", ErrScheduleExhausted, err)
		case errors.Is(err, port.ErrFireNowNotLeader):
			return port.ScheduleFire{}, fmt.Errorf("%w: %v", ErrScheduleNotLeader, err)
		default:
			return port.ScheduleFire{}, scheduleNotFoundErr(err, name)
		}
	}
	fire.ScheduleName = name
	return fire, nil
}

// SetScheduler wires a scheduler onto the manager. It is the late-bind seam for
// the scheduled-tasks tick loop (issue #189): buildScheduler needs the
// Service for the FireFunc, so the scheduler is built AFTER NewService and
// attached here. Nil-safe.
func (m *scheduleManager) SetScheduler(sch ScheduleFirer) {
	if sch == nil {
		m.scheduler.Store(nil)
		return
	}
	m.scheduler.Store(&sch)
}

// activeScheduler returns the wired scheduler, or nil when none is.
func (m *scheduleManager) activeScheduler() ScheduleFirer {
	if p := m.scheduler.Load(); p != nil {
		return *p
	}
	return nil
}

// SetScheduleMinInterval injects the scheduler cadence floor the create-seam
// enforces (the composition half of
// scheduler.Config.MinInterval / app Config.SchedulerMinInterval). It lives on the manager, NOT
// the scheduler: the floor guards the SHARED validateScheduleSpec — the
// Schedule tool's create AND the REST/gRPC create — whether or not the tick
// loop runs (a --no-scheduler deployment still manages schedules manually).
// 0 disables the floor. Called once by composition before serving; atomic so
// an in-flight create never tears against it.
func (m *scheduleManager) SetScheduleMinInterval(d time.Duration) {
	m.scheduleMinIntervalNanos.Store(int64(d))
}

// HasScheduler reports whether a scheduler was wired into this manager. It is
// the read-side companion to SetScheduler: nil-safe (the byte-identical
// default wires no scheduler).
func (m *scheduleManager) HasScheduler() bool {
	return m.scheduler.Load() != nil
}

// scheduleEventType maps the payload Kind ("fired"/"skipped"/"failed") to the
// session EventType const. An unknown kind falls back to EvScheduleFired (the
// benign default — never silently drops the event).
func scheduleEventType(kind string) session.EventType {
	switch kind {
	case "skipped":
		return session.EvScheduleSkipped
	case "failed":
		return session.EvScheduleFailed
	default:
		return session.EvScheduleFired
	}
}

// Compile-time assertion that *scheduleManager satisfies port.ScheduleManager
// (all nine verbs). The Service delegates to this interface; the agent-layer
// Schedule tool consumes it.
var (
	_ port.ScheduleManager     = (*scheduleManager)(nil)
	_ port.ScheduleSetupReader = (*scheduleManager)(nil)
)
