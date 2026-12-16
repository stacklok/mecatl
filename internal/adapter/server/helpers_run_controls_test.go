package server_test

import (
	"context"
	"iter"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func newControlLifecycleService(
	t *testing.T,
	store port.SessionStore,
	llm port.LLMProvider,
	ran *atomic.Int64,
	lease port.SessionLease,
	await func(context.Context, string, string) error,
) *server.Service {
	t.Helper()
	cat := tool.NewCatalog()
	cat.MustRegister(&writeAskTool{ran: ran})
	eng := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: cat,
		Policy:  permpolicy.NewPolicy(nil, permstore.New()),
		Model:   "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: eng, Store: store, SessionLease: lease, LeaseOwner: "control-lifecycle",
		LeaseTTL: time.Hour, LeaseRenewInterval: 30 * time.Minute,
		AwaitContextWindow: await,
		Now:                func() time.Time { return time.Unix(0, 0) },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func makePlanControlSession(t *testing.T, id session.SessionID) *session.Session {
	t.Helper()
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	sess := session.New(id, session.ModePlan, ref, session.Limits{}, time.Unix(0, 0))
	sess.BeginRun("run-" + string(id))
	if err := sess.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	call := session.NewToolCall("plan-call", "PresentPlan", []byte(`{"plan":"one"}`))
	if err := sess.RecordAssistant(session.NewAssistantMessage("", "", []session.ToolCall{call})); err != nil {
		t.Fatal(err)
	}
	if err := sess.PauseForApproval(session.PendingAsk{
		AskID: "plan-ask", Tool: "PresentPlan", Call: call.ID, Origin: session.ApprovalOriginPlan,
	}); err != nil {
		t.Fatal(err)
	}
	return sess
}

func makePersistedControlSession(t *testing.T, id session.SessionID) (*session.Session, session.PendingAsk) {
	t.Helper()
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	sess := session.New(id, session.ModeDefault, ref, session.Limits{}, time.Unix(0, 0))
	sess.BeginRun("run-" + string(id))
	if err := sess.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	call := session.NewToolCall("durable-call", "Write", []byte(`{}`))
	if err := sess.RecordAssistant(session.NewAssistantMessage("", "", []session.ToolCall{call})); err != nil {
		t.Fatal(err)
	}
	ask := session.PendingAsk{AskID: "durable-ask", Tool: "Write", Call: call.ID, Origin: session.ApprovalOriginPermission}
	if err := sess.PauseForApproval(ask); err != nil {
		t.Fatal(err)
	}
	return sess, ask
}

type closeJoinProvider struct {
	entered   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

func (p *closeJoinProvider) Stream(ctx context.Context, _ port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	return func(yield func(port.Chunk, error) bool) {
		close(p.entered)
		<-ctx.Done()
		close(p.cancelled)
		<-p.release
		yield(port.Chunk{Kind: port.ChunkDone, Stop: session.StopCancelled}, nil)
	}, nil
}

func (*closeJoinProvider) Capabilities() port.ProviderCapabilities {
	return port.ProviderCapabilities{}
}
