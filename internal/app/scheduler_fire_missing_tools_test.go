package app

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
	"github.com/stacklok/mecatl/internal/syscaller"
)

// missingToolsBroker is an MCP broker whose attachments install a scheduled
// run's catalogue that lacks calendar.agenda, after which the run's engine
// cannot be built: the run's admission fails after its listing.
type missingToolsBroker struct{ failBuild *atomic.Bool }

func (b missingToolsBroker) AttachSession(context.Context, session.SessionID) (brokercontract.Attachment, brokercontract.AttachOutcome, error) {
	return missingToolsAttachment{failBuild: b.failBuild}, brokercontract.AttachCreated, nil
}

func (missingToolsBroker) DeleteSession(context.Context, session.SessionID) (brokercontract.DeleteOutcome, error) {
	return brokercontract.DeleteDeleted, nil
}

type missingToolsAttachment struct {
	brokercontract.Attachment
	failBuild *atomic.Bool
}

func (missingToolsAttachment) Binding() session.ExternalBinding { return "binding" }
func (missingToolsAttachment) Commit(context.Context) error     { return nil }
func (missingToolsAttachment) Tools() []tool.Tool               { return nil }
func (missingToolsAttachment) CallMcpWithQueryTool() tool.Tool  { return nil }
func (missingToolsAttachment) Close(context.Context) (brokercontract.CloseOutcome, error) {
	return brokercontract.CloseClosed, nil
}

func (a missingToolsAttachment) InstallScheduledRunCatalogue(context.Context, brokercontract.ScheduledRunListing) (brokercontract.ScheduledRunCatalogue, error) {
	a.failBuild.Store(true)
	return brokercontract.NewScheduledRunCatalogue(nil, []string{"calendar.agenda"})
}

// TestFailedScheduledFireNamesTheMissingTools runs the real fire function on
// a run whose listing lacked a recorded tool and whose admission then
// failed: the failed fire's record still names the missing tool.
func TestFailedScheduledFireNamesTheMissingTools(t *testing.T) {
	store, err := jsonlstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := newIdentityBroker(t.Context(), Config{}, testBrokerFile(t, brokerconfigtest.Options{}), nil)
	if err != nil {
		t.Fatal(err)
	}
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	failBuild := &atomic.Bool{}
	engine := agent.NewEngine(agent.Deps{
		LLM: llm, Catalog: tool.NewCatalog(), Model: "test-model", Store: store,
		Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
	})
	svc, err := newTestServerService(server.Config{
		Engine: engine, Store: store, Now: time.Now, DefaultCapabilities: llm.Capabilities(),
		EventLog: store, Diagnostics: port.NopDiagnostics{},
		IdentityBroker:      identitybroker.NewInProcess(identitybroker.UnverifiedAuthenticator{Name: identityBrokerWorkload}, ib.core),
		IdentityDefinitions: definitionRefs(ib.definitions),
		ScheduleSetup:       server.ScheduleSetupConfig{Enabled: true},
		MCPBroker:           missingToolsBroker{failBuild: failBuild},
		SessionEngineWithTools: func(context.Context, server.ProviderSelector, []mcp.ServerConfig, server.SessionProfile, string, session.PermissionMode, []tool.Tool, []string) (server.SessionEngineResult, error) {
			if failBuild.Load() {
				return server.SessionEngineResult{}, errors.New("engine unavailable")
			}
			return server.SessionEngineResult{Engine: engine}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fire := makeFireFunc(svc, store.ScheduleStore(), defaultFireTimeout, nil)
	owner := alicePrincipal
	sched := port.Schedule{Spec: port.ScheduleSpec{
		Name: "missing-fire", Prompt: "say hi", Mode: session.ModePlan, Owner: &owner,
		EnvironmentRef: session.EnvironmentRef{Kind: session.EnvKindLocal, ID: t.TempDir(), Revision: "in-tree-v1"},
		PlacementScope: "legacy-local",
	}}
	rec, err := fire(syscaller.Context(context.Background(), syscaller.RootScheduler), sched, time.Now())
	if err == nil || rec.Stop != session.StopError {
		t.Fatalf("fire = %+v, %v; want a fire failed at admission", rec, err)
	}
	if !slices.Equal(rec.MissingTools, []string{"calendar.agenda"}) || llm.Calls() != 0 {
		t.Fatalf("failed fire = %+v after %d model turns, want calendar.agenda named missing and no model turn", rec, llm.Calls())
	}
}
