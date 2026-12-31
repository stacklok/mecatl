package toolcatalog

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// Config configures a new Catalog. Slices are copied by New so later caller
// mutations do not affect the Catalog.
type Config struct {
	// Filters optionally restrict which registered entries appear in projected
	// session.ToolCatalog values. Evaluated in order; all must return true.
	// Nil entries are rejected (see New).
	Filters []CatalogFilter
	// SyncPolicy controls when PrepareTurn publishes the projected catalog.
	// The zero value is SyncExplicitOnly; undefined values are rejected (see New).
	SyncPolicy SyncPolicy
	// PrepareInterceptors wrap the owning Adapter.Prepare in outer-to-inner
	// order (index 0 is outermost). Nil entries are rejected (see New).
	PrepareInterceptors []PrepareInterceptor
	// ExecuteInterceptors wrap the owning Adapter.Execute in outer-to-inner
	// order (index 0 is outermost). Nil entries are rejected (see New).
	ExecuteInterceptors []ExecuteInterceptor
}

// Catalog is one session's tool inventory: it manages registered tool
// Adapters, projects deterministic filtered session.ToolCatalog replacements
// for SessionRuntime pre-turn authoring, and implements toolexec.Executor with
// composable PrepareInterceptor / ExecuteInterceptor chains.
//
// Inventory may change mid-run; see Prepare and Execute for how a call is
// resolved against a concurrent change.
//
// A Catalog is bound 1:1 to the SessionID passed to New: its inventory, sync
// state, and dispatch pins are never shared across sessions, and inputs scoped
// to another session fail closed. Hosts construct one Catalog per
// SessionRuntime (typically in a sessionruntime.ConfigFunc), wire both
// ToolExecutor and PrepareTurn, and own any host-side reachability and
// shutdown cleanup of it.
//
// Catalog is safe for concurrent use across parallel read waves and
// concurrent registry mutations. A nil or zero Catalog fails closed: mutating,
// projection, PrepareTurn, Prepare, and Execute calls return ErrInvalid (as
// does a nil ctx), Classify returns toolexec.ConcurrencySerial, SessionID
// returns the zero SessionID, and RequestSync is a no-op.
type Catalog struct {
	sessionID           sessionid.SessionID
	filters             []CatalogFilter
	syncPolicy          SyncPolicy
	prepareInterceptors []PrepareInterceptor
	executeInterceptors []ExecuteInterceptor

	// state holds the current immutable registry snapshot and sync request
	// sequence so readers observe inventory and syncReqSeq atomically without
	// locking regMu.
	state atomic.Pointer[registryState]

	// regMu serializes Register, Update, Unregister, and RequestSync updates to
	// state. Lock order: regMu, syncMu, and pinMu are never nested.
	regMu sync.Mutex

	// syncMu guards RequestSync acknowledgement. ackedSyncSeq is the highest
	// syncReqSeq known to be satisfied by an accepted catalog; pendingSyncSeq
	// and pendingCatalog record the last published projection so a later turn
	// acknowledges only the requests that publication covered, never a
	// RequestSync made after it.
	syncMu         sync.Mutex
	ackedSyncSeq   uint64
	pendingSyncSeq uint64
	pendingCatalog *session.ToolCatalog

	// pinned holds Prepare -> Execute pins of prepared calls.
	pinMu  sync.Mutex
	pinned map[session.RequestedCallID]pinnedCall
}

// New constructs a validated Catalog bound to sessionID. It returns ErrInvalid
// for an invalid sessionID, an undefined cfg.SyncPolicy, or nil entries in
// Filters, PrepareInterceptors, or ExecuteInterceptors.
func New(sessionID sessionid.SessionID, cfg Config) (*Catalog, error) {
	if !sessionID.Valid() {
		return nil, ErrInvalid
	}
	if !cfg.SyncPolicy.Valid() {
		return nil, ErrInvalid
	}
	for _, f := range cfg.Filters {
		if f == nil {
			return nil, ErrInvalid
		}
	}
	for _, p := range cfg.PrepareInterceptors {
		if p == nil {
			return nil, ErrInvalid
		}
	}
	for _, e := range cfg.ExecuteInterceptors {
		if e == nil {
			return nil, ErrInvalid
		}
	}

	c := &Catalog{
		sessionID:           sessionID,
		filters:             slices.Clone(cfg.Filters),
		syncPolicy:          cfg.SyncPolicy,
		prepareInterceptors: slices.Clone(cfg.PrepareInterceptors),
		executeInterceptors: slices.Clone(cfg.ExecuteInterceptors),
		pinned:              make(map[session.RequestedCallID]pinnedCall),
	}
	c.state.Store(&registryState{
		adapters: make(map[string]registeredAdapter),
		tools:    make(map[string]registeredTool),
	})
	return c, nil
}

// SessionID returns the session c is bound to.
func (c *Catalog) SessionID() sessionid.SessionID {
	if c.currentState() == nil {
		return sessionid.SessionID{}
	}
	return c.sessionID
}

// Register adds adapter and its detached entries atomically. It fails without
// mutating state with ErrInvalid, ErrDuplicateAdapter, or ErrDuplicateTool.
//
// Register does not request a sync; Config.SyncPolicy decides whether and when
// live inventory changes publish into session history.
func (c *Catalog) Register(adapter Adapter, entries []ToolEntry) error {
	if c.currentState() == nil || adapter == nil {
		return ErrInvalid
	}
	adapterID := adapter.ID()
	if adapterID == "" || !utf8.ValidString(adapterID) {
		return ErrInvalid
	}
	cloned, err := validateEntries(entries)
	if err != nil {
		return err
	}

	c.regMu.Lock()
	defer c.regMu.Unlock()

	prev := c.state.Load()
	if _, exists := prev.adapters[adapterID]; exists {
		return ErrDuplicateAdapter
	}
	for _, entry := range cloned {
		if _, exists := prev.tools[entry.Definition.Name]; exists {
			return ErrDuplicateTool
		}
	}

	reg := &adapterRegistration{id: adapterID, adapter: adapter}
	nextAdapters := maps.Clone(prev.adapters)
	nextTools := maps.Clone(prev.tools)
	ownedNames := make([]string, len(cloned))
	for i, entry := range cloned {
		name := entry.Definition.Name
		ownedNames[i] = name
		nextTools[name] = registeredTool{reg: reg, entry: entry}
	}
	nextAdapters[adapterID] = registeredAdapter{reg: reg, tools: ownedNames}

	c.state.Store(prev.withInventory(nextAdapters, nextTools))
	return nil
}

// Update replaces adapterID's owned tool set atomically (adding, removing, or
// redefining tools) while keeping its registration, so prepared calls of
// tools that remain registered still execute. It fails without mutating state
// with ErrInvalid, ErrUnknownAdapter, or ErrDuplicateTool.
//
// Update does not request a sync.
func (c *Catalog) Update(adapterID string, entries []ToolEntry) error {
	if c.currentState() == nil || adapterID == "" || !utf8.ValidString(adapterID) {
		return ErrInvalid
	}
	cloned, err := validateEntries(entries)
	if err != nil {
		return err
	}

	c.regMu.Lock()
	defer c.regMu.Unlock()

	prev := c.state.Load()
	existing, exists := prev.adapters[adapterID]
	if !exists {
		return ErrUnknownAdapter
	}
	for _, entry := range cloned {
		if owner, taken := prev.tools[entry.Definition.Name]; taken && owner.reg.id != adapterID {
			return ErrDuplicateTool
		}
	}

	nextAdapters := maps.Clone(prev.adapters)
	nextTools := maps.Clone(prev.tools)
	for _, oldName := range existing.tools {
		delete(nextTools, oldName)
	}
	ownedNames := make([]string, len(cloned))
	for i, entry := range cloned {
		name := entry.Definition.Name
		ownedNames[i] = name
		nextTools[name] = registeredTool{reg: existing.reg, entry: entry}
	}
	nextAdapters[adapterID] = registeredAdapter{reg: existing.reg, tools: ownedNames}

	c.state.Store(prev.withInventory(nextAdapters, nextTools))
	return nil
}

// Unregister removes adapterID and all of its registered tools atomically. It
// fails with ErrInvalid or ErrUnknownAdapter.
//
// Unregister does not wait for already-admitted in-flight Execute calls; hosts
// must keep the adapter's transport alive until in-flight calls drain or accept
// Indeterminate dispositions. A later Register under the same ID is a new
// registration: calls prepared before it settle as
// session.ToolNotInvokedUnavailable (see Execute).
func (c *Catalog) Unregister(adapterID string) error {
	if c.currentState() == nil || adapterID == "" || !utf8.ValidString(adapterID) {
		return ErrInvalid
	}

	c.regMu.Lock()
	defer c.regMu.Unlock()

	prev := c.state.Load()
	existing, exists := prev.adapters[adapterID]
	if !exists {
		return ErrUnknownAdapter
	}

	nextAdapters := maps.Clone(prev.adapters)
	nextTools := maps.Clone(prev.tools)
	delete(nextAdapters, adapterID)
	for _, oldName := range existing.tools {
		delete(nextTools, oldName)
	}

	c.state.Store(prev.withInventory(nextAdapters, nextTools))
	return nil
}

// RequestSync makes later PrepareTurn calls publish a differing projection
// under every SyncPolicy until a projection published after the request is
// observed as accepted (or the accepted catalog already matches). It therefore
// survives failed or abandoned turn commits, and a RequestSync made after a
// publication is not satisfied by that publication. Inventory changes that
// complete before RequestSync is called are covered by it.
func (c *Catalog) RequestSync() {
	if c.currentState() == nil {
		return
	}

	c.regMu.Lock()
	defer c.regMu.Unlock()

	next := *c.state.Load()
	next.syncReqSeq++
	c.state.Store(&next)
}

// Project computes a deterministic, name-sorted, detached session.ToolCatalog
// from the current registry state by evaluating Config.Filters in order. It
// returns ErrInvalid when snap belongs to another session; ctx.Err() and
// filter errors propagate unchanged.
func (c *Catalog) Project(ctx context.Context, snap session.Snapshot) (session.ToolCatalog, error) {
	state := c.currentState()
	if state == nil || ctx == nil || snap.SessionID() != c.sessionID {
		return session.ToolCatalog{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return session.ToolCatalog{}, err
	}
	return c.projectState(ctx, snap, state)
}

// PrepareTurn implements sessionruntime.TurnPreparer. When the projected
// catalog differs from in.Snapshot.ToolCatalog() and Config.SyncPolicy or an
// outstanding RequestSync calls for publication, it returns a closure
// authoring ReplaceToolCatalog of that projection; otherwise it returns
// (nil, nil). It returns ErrInvalid when in.Snapshot belongs to another
// session; ctx.Err() and filter errors propagate unchanged.
//
// PrepareTurn must only run between tool batches; it discards Prepare ->
// Execute pins left by a previous (for example failed or canceled) batch.
func (c *Catalog) PrepareTurn(ctx context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
	state := c.currentState()
	if state == nil || ctx == nil || in.Snapshot.SessionID() != c.sessionID {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// No tool batch is active between turns, so every leftover pin is stale.
	c.pinMu.Lock()
	clear(c.pinned)
	c.pinMu.Unlock()

	projected, err := c.projectState(ctx, in.Snapshot, state)
	if err != nil {
		return nil, err
	}
	current, hasCurrent := in.Snapshot.ToolCatalog()
	matches := hasCurrent && catalogMatchesView(current, &projected)

	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	// Acknowledge only the request sequence the accepted publication covered
	// (see syncMu).
	if c.pendingSyncSeq > c.ackedSyncSeq && c.pendingCatalog != nil &&
		hasCurrent && catalogMatchesView(current, c.pendingCatalog) {
		c.ackedSyncSeq = c.pendingSyncSeq
		c.pendingCatalog = nil
	}
	syncRequested := state.syncReqSeq > c.ackedSyncSeq
	if matches {
		c.ackedSyncSeq = max(c.ackedSyncSeq, state.syncReqSeq)
		c.pendingSyncSeq = 0
		c.pendingCatalog = nil
		return nil, nil
	}

	var publish bool
	switch c.syncPolicy {
	case SyncExplicitOnly:
		publish = !hasCurrent || syncRequested
	case SyncOnRunStart:
		publish = !hasCurrent || syncRequested || in.Turn == 1
	case SyncOnChange:
		publish = true
	}
	if !publish {
		return nil, nil
	}

	c.pendingSyncSeq = state.syncReqSeq
	c.pendingCatalog = &projected
	return replaceCatalogAuthor(projected), nil
}

// --- Package-internal catalog state ---

// registryState is an immutable snapshot of registered adapters, tools, and
// syncReqSeq (see Catalog.state).
type registryState struct {
	adapters   map[string]registeredAdapter
	tools      map[string]registeredTool
	ordered    []registeredTool
	syncReqSeq uint64
}

// adapterRegistration is the immutable identity of one Register call, shared
// by Update and compared by pointer to detect Unregister + Register under the
// same ID without comparing Adapter values, which may be uncomparable. It must
// stay non-zero-sized so distinct live allocations have distinct addresses.
type adapterRegistration struct {
	id      string
	adapter Adapter
}

type registeredAdapter struct {
	reg   *adapterRegistration
	tools []string
}

type registeredTool struct {
	reg   *adapterRegistration
	entry ToolEntry
}

// pinnedCall carries a prepared call's owning registration and metadata from
// Prepare to Execute.
type pinnedCall struct {
	reg      *adapterRegistration
	metadata ToolMetadata
}

// currentState returns the current immutable registryState, or nil for a nil or
// zero Catalog.
func (c *Catalog) currentState() *registryState {
	if c == nil {
		return nil
	}
	return c.state.Load()
}

// ownsCall reports whether callID is scoped to c's session.
func (c *Catalog) ownsCall(callID session.RequestedCallID) bool {
	return callID.RequestID().RunID().SessionID() == c.sessionID
}

func (c *Catalog) setPin(callID session.RequestedCallID, pin pinnedCall) {
	c.pinMu.Lock()
	c.pinned[callID] = pin
	c.pinMu.Unlock()
}

func (c *Catalog) takePin(callID session.RequestedCallID) (pinnedCall, bool) {
	c.pinMu.Lock()
	pin, ok := c.pinned[callID]
	delete(c.pinned, callID)
	c.pinMu.Unlock()
	return pin, ok
}

// --- File-private catalog helpers ---

func (s *registryState) withInventory(adapters map[string]registeredAdapter, tools map[string]registeredTool) *registryState {
	next := *s
	next.adapters = adapters
	next.tools = tools
	next.ordered = buildOrderedTools(tools)
	return &next
}

func validateEntries(entries []ToolEntry) ([]ToolEntry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(entries))
	cloned := make([]ToolEntry, len(entries))
	for i, entry := range entries {
		if err := entry.Definition.Validate(); err != nil {
			return nil, ErrInvalid
		}
		if _, dup := seen[entry.Definition.Name]; dup {
			return nil, ErrDuplicateTool
		}
		seen[entry.Definition.Name] = struct{}{}
		cloned[i] = entry.Clone()
	}
	return cloned, nil
}

func buildOrderedTools(tools map[string]registeredTool) []registeredTool {
	ordered := slices.Collect(maps.Values(tools))
	slices.SortFunc(ordered, func(a, b registeredTool) int {
		return cmp.Compare(a.entry.Definition.Name, b.entry.Definition.Name)
	})
	return ordered
}

func (c *Catalog) projectState(ctx context.Context, snap session.Snapshot, state *registryState) (session.ToolCatalog, error) {
	var tools []session.ToolDefinition
	for _, rt := range state.ordered {
		if err := ctx.Err(); err != nil {
			return session.ToolCatalog{}, err
		}
		included := true
		for _, filter := range c.filters {
			ok, err := filter(ctx, FilterInput{
				Snapshot:  snap,
				AdapterID: rt.reg.id,
				Entry:     rt.entry.Clone(),
			})
			if err != nil {
				return session.ToolCatalog{}, err
			}
			if !ok {
				included = false
				break
			}
		}
		if included {
			tools = append(tools, rt.entry.Definition.Clone())
		}
	}
	return session.ToolCatalog{Tools: tools}, nil
}
