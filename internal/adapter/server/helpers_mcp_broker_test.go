package server

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync/atomic"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

type connectorInspectorSpy struct {
	calls   int
	id      session.SessionID
	binding session.ExternalBinding
	result  brokercontract.ConnectorInventory
	err     error
}

func (s *connectorInspectorSpy) InspectConnectors(_ context.Context, id session.SessionID, binding session.ExternalBinding) (brokercontract.ConnectorInventory, error) {
	s.calls++
	s.id = id
	s.binding = binding
	return s.result, s.err
}

func toolNames(tools []tool.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, registered := range tools {
		names = append(names, registered.Spec().Name)
	}
	sort.Strings(names)
	return names
}

func brokerEngineResult() SessionEngineResult {
	return SessionEngineResult{Engine: agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil)}), Close: func() error { return nil }}
}

// brokerPlacementProvider binds every session to the same in-memory workspace;
// these tests exercise the broker attachment lifecycle, not placement itself.
type brokerPlacementProvider struct{}

func (brokerPlacementProvider) Bind(context.Context, PlacementBindRequest) (PlacementBinding, error) {
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}
	return PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, memfs.NewWorkspace("/workspace"), memledger.New(), nil)}, nil
}

func (brokerPlacementProvider) Reattach(_ context.Context, req PlacementReattachRequest) (PlacementBinding, error) {
	return PlacementBinding{Ref: req.Ref, Environment: tool.MustEnvironment(req.Ref, memfs.NewWorkspace(req.Ref.ID), memledger.New(), nil)}, nil
}

// successorBrokerStore fails only the successor publication, after the source
// has been created successfully.
type successorBrokerStore struct {
	*memstore.Store
	failCreate bool
}

func (s *successorBrokerStore) Create(ctx context.Context, sess *session.Session) error {
	if s.failCreate {
		return errors.New("injected successor persistence failure")
	}
	return s.Store.Create(ctx, sess)
}

type connectorStoreSpy struct {
	port.SessionStore
	saves int
	loads int
	fail  bool
}

func (s *connectorStoreSpy) Load(ctx context.Context, id session.SessionID) (*session.Session, error) {
	s.loads++
	return s.SessionStore.Load(ctx, id)
}

func (s *connectorStoreSpy) Save(ctx context.Context, sess *session.Session) error {
	s.saves++
	if s.fail {
		return errors.New("injected aggregate save failure")
	}
	return s.SessionStore.Save(ctx, sess)
}

type enrollmentTool struct {
	name     string
	executed *atomic.Int32
}

func (t enrollmentTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: t.name, Schema: json.RawMessage(`{"type":"object"}`)}
}
func (enrollmentTool) ReadOnly() bool { return true }
func (t enrollmentTool) Execute(context.Context, session.ToolCall, tool.Environment) (session.ToolResult, error) {
	if t.executed != nil {
		t.executed.Add(1)
	}
	return session.NewToolResult("call", "ok"), nil
}
