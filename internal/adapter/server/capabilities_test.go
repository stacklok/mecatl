package server_test

import (
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// noopRunner is a do-nothing tool.CommandRunner used only to construct a real
// Shell tool (NewShellTool panics on a nil runner). The test never executes it; it
// only needs the tool registered under its real catalog name so capabilities()
// reports bash=true. Driving caps from the REAL tool constructors (rather than a
// stub named "Shell") is what makes TestCapabilities a rename-drift backstop.
// (The runner is bound to the Environment at Execute time, so NewShellTool takes
// no runner now — issue #462.)

// TestCapabilitiesMediaFromProvider asserts the image/audio caps are driven by the
// composition-supplied DefaultCapabilities (the catalog ∩ adapter intersection for
// the default provider+model) — NOT the bare engine seam
// (which is adapter-only and would re-introduce the catalog gap): a default capability
// of image-only surfaces over the gRPC CreateSession response as image=true,
// audio=false. This is the gate the client's @-mention file-attach UX reads.
func TestCapabilitiesMediaFromProvider(t *testing.T) {
	cat := tool.NewCatalog()
	engine := agent.NewEngine(agent.Deps{
		LLM:     mockllm.NewWith([]mockllm.Option{mockllm.WithCapabilities(port.ProviderCapabilities{Image: true})}),
		Catalog: cat,
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: engine,
		Store:  memstore.New(),

		Now: func() time.Time { return time.Unix(0, 0) },
		// The server reads DefaultCapabilities (composition-computed), not the engine.
		DefaultCapabilities: port.ProviderCapabilities{Image: true},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	caps := capsFromCreate(t, svc)
	if caps == nil {
		t.Fatal("capabilities not populated on CreateSession response")
	}
	if !caps.GetImage() {
		t.Errorf("image cap = false, want true (provider advertises images)")
	}
	if caps.GetAudio() {
		t.Errorf("audio cap = true, want false (provider does not advertise audio)")
	}
}

// TestCapabilitiesAgentsFromSnapshot asserts the agents cap flips with a
// non-empty Config.Agents snapshot (the resolved agent-definition registry that
// backs ListAgents) and is false when the snapshot is empty. It is independent of
// the teams cap (the run-path member-engine): defs are browsable without teams.
func TestCapabilitiesAgentsFromSnapshot(t *testing.T) {
	newSvc := func(agents []*mecatlv1.AgentInfo) *server.Service {
		t.Helper()
		engine := agent.NewEngine(agent.Deps{
			LLM:     mockllm.New(mockllm.TextTurn("x")),
			Catalog: tool.NewCatalog(),
			Policy:  permpolicy.NewPolicy(nil, nil),
			Model:   "test-model",
		})
		svc, err := newPlacementTestService(server.Config{
			Engine: engine,
			Store:  memstore.New(),

			Now:    func() time.Time { return time.Unix(0, 0) },
			Agents: agents,
		})
		if err != nil {
			t.Fatalf("new service: %v", err)
		}
		return svc
	}

	// Non-empty snapshot → agents=true, even with teams off.
	on := capsFromCreate(t, newSvc([]*mecatlv1.AgentInfo{{Name: "scout", Description: "explore"}}))
	if !on.GetAgents() {
		t.Errorf("agents cap = false, want true (non-empty Agents snapshot)")
	}
	if on.GetTeams() {
		t.Errorf("teams cap = true, want false (no member engine) — agents must be independent of teams")
	}

	// Empty snapshot → agents=false.
	off := capsFromCreate(t, newSvc(nil))
	if off.GetAgents() {
		t.Errorf("agents cap = true, want false (empty Agents snapshot)")
	}
}
