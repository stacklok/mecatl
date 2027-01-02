package runtimetest

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
)

// Policies groups the default resource bounds returned by [DefaultPolicies].
// To tighten bounds on a SessionRuntime, set Session.Policy and History on the
// sessionruntime.Config passed to [CreateRuntime] or [LoadRuntime]; Limits
// exposes the matching codec bounds for callers such as modelrequest.Reconstruct.
type Policies struct {
	// Limits bounds codec input; DefaultPolicies reuses it for Session and History.
	Limits codec.Limits
	// Session is the passive Session policy.
	Session session.Policy
	// History is the History resource policy.
	History history.Policy
}

// DefaultPolicies returns generous bounded policies suitable for offline
// composition tests.
func DefaultPolicies() Policies {
	l := codec.Limits{
		MaxBytes:              64 * 1024,
		MaxStringBytes:        16 * 1024,
		MaxByteStringBytes:    16 * 1024,
		MaxArrayElements:      128,
		MaxMapPairs:           128,
		MaxDepth:              12,
		MaxNodes:              8192,
		MaxCollectionElements: 2048,
	}
	return Policies{
		Limits: l,
		Session: session.Policy{
			CommitLimits:           l,
			PayloadLimits:          l,
			MaxRecordsPerCommit:    32,
			SoftMaxRetainedRecords: 256,
			MaxRetainedRecords:     256,
			SoftMaxPayloadBytes:    512 * 1024,
			MaxPayloadBytes:        512 * 1024,
			SoftMaxDecodedWork:     1 << 24,
			MaxDecodedWork:         1 << 24,
		},
		History: history.Policy{
			CommitLimits:   l,
			RetryWindow:    16,
			MaxPageBytes:   l.MaxBytes,
			MaxPageCommits: 16,
		},
	}
}

// ManagerOption adjusts the resourcegroup.ManagerConfig built by [NewManager].
type ManagerOption func(*resourcegroup.ManagerConfig)

// NewManager returns a resourcegroup.Manager resolving storage through store
// and timing leases on leaseClock (nil means [WallClock]), with short bounds
// suited to tests. It fails t on construction errors and registers a cleanup
// that shuts the Manager down, so callers need not. Nil opts are skipped.
func NewManager(t testing.TB, store *RecordingStore, leaseClock resourcegroup.Clock, opts ...ManagerOption) *resourcegroup.Manager {
	t.Helper()
	if leaseClock == nil {
		leaseClock = WallClock{}
	}
	cfg := resourcegroup.ManagerConfig{
		ResolveStorage:  store.Resolve,
		Clock:           leaseClock,
		LeaseDuration:   5 * time.Second,
		RenewInterval:   1 * time.Second,
		AttemptTimeout:  2 * time.Second,
		RetryInterval:   25 * time.Millisecond,
		ShutdownTimeout: 2 * time.Second,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	mgr, err := resourcegroup.NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})
	return mgr
}

// CreateRuntime creates a new SessionRuntime in group, failing t on error. Zero
// cfg fields are filled with test defaults: [WallClock], [DefaultPolicies]
// Session and History policies, Session.InstanceID 1, a 2 second CommitTimeout,
// and a 5 second SettlementTimeout.
//
//nolint:revive // context-as-argument: testing.TB comes first in test helpers
func CreateRuntime(t testing.TB, ctx context.Context, group *resourcegroup.Group, cfg sessionruntime.Config) (*sessionruntime.SessionRuntime, sessionid.SessionID) {
	t.Helper()
	rt, sid, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(applyRuntimeDefaults(cfg)))
	if err != nil {
		t.Fatalf("sessionruntime.Create: %v", err)
	}
	return rt, sid
}

// LoadRuntime loads session sid from group, failing t on error. cfg defaults
// follow [CreateRuntime].
//
//nolint:revive // context-as-argument: testing.TB comes first in test helpers
func LoadRuntime(t testing.TB, ctx context.Context, group *resourcegroup.Group, sid sessionid.SessionID, cfg sessionruntime.Config) *sessionruntime.SessionRuntime {
	t.Helper()
	rt, err := sessionruntime.Load(ctx, group, sid, sessionruntime.StaticConfig(applyRuntimeDefaults(cfg)))
	if err != nil {
		t.Fatalf("sessionruntime.Load: %v", err)
	}
	return rt
}

// SwitchBindingOnTurn1 returns a sessionruntime.Config option installing a
// PrepareTurn that, before each run's first request, authors the ModelBinding
// currently held in next; a nil next value leaves the binding alone. It
// replaces any PrepareTurn already set on the Config.
func SwitchBindingOnTurn1(next *atomic.Pointer[session.ModelBinding]) func(*sessionruntime.Config) {
	return func(c *sessionruntime.Config) {
		c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
			b := next.Load()
			if in.Turn != 1 || b == nil {
				return nil, nil
			}
			return func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(*b) }, nil
		}
	}
}

// --- File-private helpers ---

// applyRuntimeDefaults fills only zero fields so callers keep exact overrides.
func applyRuntimeDefaults(cfg sessionruntime.Config) sessionruntime.Config {
	defaults := DefaultPolicies()
	if cfg.Clock == nil {
		cfg.Clock = WallClock{}
	}
	if cfg.Session.Policy == (session.Policy{}) {
		cfg.Session.Policy = defaults.Session
	}
	if cfg.Session.InstanceID == 0 {
		cfg.Session.InstanceID = 1
	}
	if cfg.History == (history.Policy{}) {
		cfg.History = defaults.History
	}
	if cfg.CommitTimeout == 0 {
		cfg.CommitTimeout = 2 * time.Second
	}
	if cfg.SettlementTimeout == 0 {
		cfg.SettlementTimeout = 5 * time.Second
	}
	return cfg
}
