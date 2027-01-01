package runtimetest

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
)

func TestDefaultPoliciesValidate(t *testing.T) {
	p := DefaultPolicies()
	if err := p.Session.Validate(); err != nil {
		t.Fatalf("Session.Validate: %v", err)
	}
	if err := p.History.Validate(); err != nil {
		t.Fatalf("History.Validate: %v", err)
	}
}

func TestCreateAndLoadRuntime(t *testing.T) {
	ctx := context.Background()
	store := NewRecordingStore(nil)
	mgr := NewManager(t, store, nil, nil, func(cfg *resourcegroup.ManagerConfig) { cfg.RetryInterval = 10 * time.Millisecond })
	group, err := mgr.Load(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}
	rt, sid := CreateRuntime(t, ctx, group, sessionruntime.Config{})
	if store.CommitCount() == 0 {
		t.Fatal("CreateRuntime accepted no root commit")
	}
	if got := LoadRuntime(t, ctx, group, sid, sessionruntime.Config{}); got.ID() != rt.ID() {
		t.Fatalf("LoadRuntime ID = %v, want %v", got.ID(), rt.ID())
	}
}

func TestApplyRuntimeDefaultsKeepsOverrides(t *testing.T) {
	cfg := sessionruntime.Config{CommitTimeout: time.Second, SettlementTimeout: 3 * time.Second}
	cfg.Session.InstanceID = 7
	cfg.Clock = FrozenClock{}
	got := applyRuntimeDefaults(cfg)
	if got.CommitTimeout != time.Second || got.SettlementTimeout != 3*time.Second || got.Session.InstanceID != 7 {
		t.Fatalf("overrides replaced: %+v", got)
	}
	if _, ok := got.Clock.(FrozenClock); !ok {
		t.Fatalf("Clock = %T, want FrozenClock", got.Clock)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("defaulted Config invalid: %v", err)
	}
}
