package serverintegration

// Copies of the serverkit/server test helpers that the store-backed tests moved
// here use (#3196): those tests need a real store backend (jsonlstore,
// redisstore), which the serverkit module does not depend on.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
	"github.com/stacklok/mecatl/serverkit/server/servertest"
)

var (
	alice = &session.Principal{Issuer: "https://idp.example/alice-realm", Subject: "alice", GrantType: session.GrantTypeUser, Name: "Alice"}
	bob   = &session.Principal{Issuer: "https://idp.example/bob-realm", Subject: "bob", GrantType: session.GrantTypeUser, Name: "Bob"}
)

// ownerOf is the assertion helper: it reports the session/row owner as a
// comparable value, treating nil as "unowned" without dereferencing.
func ownerOf(p *session.Principal) session.Principal {
	if p == nil {
		return session.Principal{}
	}
	return *p
}

// rowFor returns the ListSessions row for id, or fails.
func rowFor(t *testing.T, rows []server.SessionSummary, id session.SessionID) server.SessionSummary {
	t.Helper()
	for _, r := range rows {
		if r.SessionID == string(id) {
			return r
		}
	}
	t.Fatalf("no ListSessions row for %q (rows: %+v)", id, rows)
	return server.SessionSummary{}
}

func callerSchedule(name string) port.ScheduleSpec {
	return port.ScheduleSpec{Name: name, Prompt: "do work", Mode: session.ModePlan, Trigger: port.TriggerSpec{OneShot: time.Now().Add(time.Hour)}}
}

// listSessionsService builds a Service over a jsonlstore. DefaultResolvedModel is
// set to "test-model" so the tests can assert ListSessions does NOT fall back to
// it for a session with its own persisted ModelID (M1: a non-live row must report
// sess.ModelID, never the default engine's model).
func listSessionsService(t *testing.T, store port.SessionStore) *server.Service {
	t.Helper()
	llm := mockllm.New(mockllm.TextTurn("hi"))
	engine := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine: engine,
		Store:  store,

		Now: func() time.Time { return time.Unix(0, 0) },
		DefaultResolvedModel: server.ResolvedModel{
			ProviderID: "openai",
			ModelID:    "test-model",
		},
		DefaultCapabilities: llm.Capabilities(),
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

// newServiceWithStore builds a Service over the given (shared) store, so two
// Services can be pointed at the same durable store to simulate a restart.
func newServiceWithStore(t *testing.T, store port.SessionStore) *server.Service {
	t.Helper()
	engine := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(),
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:   "test-model",
		Store:   store,
	})
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine: engine,
		Store:  store,

		Now: func() time.Time { return time.Unix(0, 0) },
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

// httpGet issues a GET against srv and returns the status code and decoded body
// into v (v may be nil to skip decoding).
func httpGet(t *testing.T, srv *httptest.Server, path string, v any) int {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if v != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	return resp.StatusCode
}

// writeAskTool is a mutating tool that asks (no floor allow) and records each
// execution into a shared counter, so a resume-from-awaiting test can prove
// exactly-once execution.
type writeAskTool struct{ ran *atomic.Int64 }

func (*writeAskTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: "Write", Description: "Write: test tool", Schema: json.RawMessage(`{"type":"object"}`)}
}

func (*writeAskTool) ReadOnly() bool { return false }

func (w *writeAskTool) Execute(_ context.Context, in session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	w.ran.Add(1)
	return session.NewToolResult(in.ID, "wrote"), nil
}

// watchService builds a Service whose durable event log is log, over a mockllm
// that answers every turn with one short text reply.
func watchService(t *testing.T, log port.EventLog, ownership bool) *server.Service {
	t.Helper()
	llm := mockllm.New(
		mockllm.ChunksTurn(mockllm.TextChunk("all "), mockllm.TextChunk("done"), mockllm.DoneChunk(session.StopEndTurn)),
		mockllm.ChunksTurn(mockllm.TextChunk("again"), mockllm.DoneChunk(session.StopEndTurn)),
		mockllm.ChunksTurn(mockllm.TextChunk("third"), mockllm.DoneChunk(session.StopEndTurn)),
	)
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine: agent.NewEngine(agent.Deps{
			LLM: llm, Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
		}),
		Store:    memstore.New(),
		EventLog: log,

		Now:                 func() time.Time { return time.Unix(0, 0) },
		DefaultCapabilities: llm.Capabilities(),
		OwnershipEnforced:   ownership,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}

// driveRunBackground drives a run from a goroutine, reporting a failure with
// Errorf (never Fatalf — see driveRun) and closing the returned channel when the
// run has finished.
func driveRunBackground(t *testing.T, client mecatlv1.HarnessServiceClient, id session.SessionID, text string) (done chan struct{}) {
	done = make(chan struct{})
	go func() {
		defer close(done)
		if err := driveRun(context.Background(), client, id, text); err != nil {
			t.Errorf("background run %q: %v", text, err)
		}
	}()
	return done
}

// waitRun blocks until a background run has finished.
//
// Every test that starts one MUST wait: t.Cleanup closes the gRPC connection, and
// a run still draining its Converse stream at that moment fails with a spurious
// "client connection is closing" rather than the assertion under test.
func waitRun(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("background run did not finish")
	}
}

// watchedRun is a session that has already had one completed run persisted.
func watchedRun(t *testing.T, log port.EventLog) (*server.Service, mecatlv1.HarnessServiceClient, session.SessionID) {
	t.Helper()
	svc := watchService(t, log, false)
	client, cleanup := servertest.DialGRPC(t, svc)
	t.Cleanup(cleanup)
	sess, err := svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	driveRunSync(t, client, sess.ID, "first")
	return svc, client, sess.ID
}

// readEventLog collects every event the EventLog recorded for id, failing on a
// per-item error (an infra fault the iterator surfaces).
func readEventLog(t *testing.T, log port.EventLog, id session.SessionID) []session.Event {
	t.Helper()
	var out []session.Event
	for ev, err := range log.Read(context.Background(), id) {
		if err != nil {
			t.Fatalf("event log read: %v", err)
		}
		out = append(out, ev)
	}
	return out
}

// typeNames projects the logged events' types for a failure message.
func typeNames(evs []session.Event) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = string(ev.Type)
	}
	return out
}

// titleService builds a Service over a jsonlstore with a no-op engine, mirroring
// listSessionsService but local to this file's title-focused tests.
func titleService(t *testing.T, store port.SessionStore) *server.Service {
	t.Helper()
	llm := mockllm.New(mockllm.Turn{Chunks: []port.Chunk{
		{Kind: port.ChunkText, Text: "hi"},
		{Kind: port.ChunkUsage, Usage: &session.Usage{InputTokens: 2, OutputTokens: 1}},
		{Kind: port.ChunkDone, Stop: session.StopEndTurn},
	}})
	eng := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine: eng,
		Store:  store,

		Now: func() time.Time { return time.Unix(0, 0) },
		DefaultResolvedModel: server.ResolvedModel{
			ProviderID: "openai",
			ModelID:    "test-model",
		},
		DefaultCapabilities: llm.Capabilities(),
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

// saveSessionWithPrompt builds a completed session that recorded ONE genuine
// user prompt (via the aggregate) — the Title seeding path the loop uses. It
// optionally seeds the snapshot Title directly (seedTitle) to test the
// non-empty snapshot branch. It returns the session after Save.
func saveSessionWithPrompt(ctx context.Context, t *testing.T, st port.SessionStore, id session.SessionID, promptText string, seedTitle bool) *session.Session {
	t.Helper()
	s := session.New(id, session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1700000000, 0).UTC())
	if err := s.BeginTurn(); err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	// Record the user prompt through the aggregate (the loop's recordPrompt path
	// uses RecordUserPromptWithParts; the title is seeded by SetTitle right after).
	if err := s.RecordUserPrompt(promptText, nil); err != nil {
		t.Fatalf("RecordUserPrompt: %v", err)
	}
	if seedTitle {
		s.SetTitle(promptText)
	}
	if err := s.RecordAssistant(session.NewAssistantMessage("ok", "", nil)); err != nil {
		t.Fatalf("RecordAssistant: %v", err)
	}
	if err := s.Complete(); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := st.Save(ctx, s); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return s
}

// newStorageReadyTestService builds a Service backed by the given store (for the
// StorageReady tests): the Service serves traffic through THIS store, so
// StorageReady pings the same client /readyz would test in production.
func newStorageReadyTestService(t *testing.T, st port.SessionStore) *server.Service {
	t.Helper()
	ps := permstore.New()
	cat := tool.NewCatalog()
	engine := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.TextTurn("ok")),
		Catalog: cat,
		Policy:  permpolicy.NewPolicy(nil, ps),
		Model:   "test-model",
	})
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine: engine,
		Store:  st,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}

func newServerTestSubagent(engine *agent.Engine, opts ...agent.SubagentOption) tool.Tool {
	opts = append(opts, agent.WithSubagentReadLedgerFactory(func() tool.ReadLedger { return memledger.New() }))
	return agent.NewSubagentTool(engine, opts...)
}

func newCountingCursorLog(inner port.CursorEventLog) *countingCursorLog {
	return &countingCursorLog{inner: inner}
}

// callerSeparationTestEnv wraps a throwaway memfs Workspace into an Environment
// for these tests' non-FS tools (InspectSubagent/InspectMember/Ask).
func callerSeparationTestEnv() tool.Environment {
	return tool.MustEnvironment(session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/ws"}, memfs.NewWorkspace("/ws"), memledger.New(), nil)
}

// driveRun sends one prompt through the gRPC Converse relay and drains it to
// completion. The relay is what persists the durable log (the loop is
// storage-agnostic), so a run has to go through it for a watch to have anything
// to replay.
//
// It returns its error rather than calling t.Fatalf because several tests drive a
// run from a goroutine (a live follow needs the run to happen while the watch is
// attached), and FailNow from a non-test goroutine does not fail the test.
func driveRun(ctx context.Context, client mecatlv1.HarnessServiceClient, id session.SessionID, text string) error {
	stream, err := client.Converse(ctx)
	if err != nil {
		return fmt.Errorf("converse: %w", err)
	}
	if err := stream.Send(&mecatlv1.ConverseRequest{Kind: &mecatlv1.ConverseRequest_Prompt{
		Prompt: &mecatlv1.Prompt{SessionId: string(id), Text: text},
	}}); err != nil {
		return fmt.Errorf("send prompt: %w", err)
	}
	_ = stream.CloseSend()
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("converse recv: %w", err)
		}
	}
}

// driveRunSync drives a run and fails the test on the calling goroutine.
func driveRunSync(t *testing.T, client mecatlv1.HarnessServiceClient, id session.SessionID, text string) {
	t.Helper()
	if err := driveRun(context.Background(), client, id, text); err != nil {
		t.Fatalf("drive run %q: %v", text, err)
	}
}

// countingCursorLog wraps a real port.CursorEventLog to count writes and, on
// demand, fail AppendEvent while leaving AppendGap working.
//
// It delegates to a REAL backend rather than reimplementing one: the invariants
// under test are about the server's write path and the watch's delivery, so a
// hand-rolled log would let a wrong cursor or a wrong record order pass.
type countingCursorLog struct {
	inner port.CursorEventLog

	mu           sync.Mutex
	appendEvents int
	appendGaps   int
	legacyAppend int
	failEvents   bool
}

func (l *countingCursorLog) failAppends(fail bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failEvents = fail
}

func (l *countingCursorLog) AppendEvent(ctx context.Context, id session.SessionID, ev session.Event) (port.Cursor, error) {
	l.mu.Lock()
	l.appendEvents++
	fail := l.failEvents
	l.mu.Unlock()
	if fail {
		return "", errAppendRejected
	}
	return l.inner.AppendEvent(ctx, id, ev)
}

func (l *countingCursorLog) AppendGap(ctx context.Context, id session.SessionID, reason string) (port.Cursor, error) {
	l.mu.Lock()
	l.appendGaps++
	l.mu.Unlock()
	return l.inner.AppendGap(ctx, id, reason)
}

// Append is the legacy port.EventLog write. Counting it is the point: with a
// cursor backend wired, the persistence chokepoint must use the cursor seam, so
// this counter staying at zero is what proves there is ONE write path rather
// than two that agree by luck.
func (l *countingCursorLog) Append(ctx context.Context, id session.SessionID, ev session.Event) error {
	l.mu.Lock()
	l.legacyAppend++
	l.mu.Unlock()
	return l.inner.Append(ctx, id, ev)
}

func (l *countingCursorLog) Read(ctx context.Context, id session.SessionID) iter.Seq2[session.Event, error] {
	return l.inner.Read(ctx, id)
}

func (l *countingCursorLog) ReadAfter(ctx context.Context, id session.SessionID, after port.Cursor, opts port.ReadOptions) iter.Seq2[port.LogRecord, error] {
	return l.inner.ReadAfter(ctx, id, after, opts)
}

var _ port.CursorEventLog = (*countingCursorLog)(nil)

// errAppendRejected is the injected backend failure the gap tiers respond to. It
// stands for the LIKELY failure — one rejected or unencodable record —
// rather than a total outage, which by construction cannot record its own
// failure.
var errAppendRejected = errors.New("backend rejected the record")
