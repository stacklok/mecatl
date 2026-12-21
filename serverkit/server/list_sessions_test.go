package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

// listSessionsService builds a Service over store. DefaultResolvedModel is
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
	svc, err := newPlacementTestService(server.Config{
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

// TestListSessionsPruneUnsupportedEmpty asserts a store that does NOT implement
// PrunableStore degrades to an empty slice + nil error (never an error).
func TestListSessionsPruneUnsupportedEmpty(t *testing.T) {
	// memstore does not implement port.PrunableStore.
	svc := listSessionsService(t, memstore.New())
	rows, err := svc.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions on non-PrunableStore: %v (want nil err)", err)
	}
	if len(rows) != 0 {
		t.Fatalf("ListSessions on non-PrunableStore returned %d rows, want 0", len(rows))
	}
}

// --- gRPC + HTTP e2e for both new RPCs --------------------------------------

// TestStreamSessionEventsGRPC drives a fixture session to completion over the
// gRPC relay, then replays it via the generated gRPC client and asserts the
// round-trip through toProto — including the log-only events a live Converse
// skips.
func TestStreamSessionEventsGRPC(t *testing.T) {
	log := memstore.NewEventLog()
	svc, cs := askingEventLogService(t, log)
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()

	driveAskingSessionToCompletion(t, client, cs.GetSessionId())
	attempt := session.NetworkAttemptPayload{SessionID: session.SessionID(cs.GetSessionId()), RunSerial: 1, Attempt: 1, MaxAttempts: 1, RetryDisposition: "retryable", StreamProgress: "precommit", Decision: "terminal", SuppressionReason: "attempts_exhausted", FailureClass: "connect"}
	if err := log.Append(context.Background(), session.SessionID(cs.GetSessionId()), session.Event{Type: session.EvNetworkAttempt, NetworkAttempt: &attempt}); err != nil {
		t.Fatal(err)
	}

	stream, err := client.StreamSessionEvents(context.Background(), &mecatlv1.StreamSessionEventsRequest{SessionId: cs.GetSessionId()})
	if err != nil {
		t.Fatalf("StreamSessionEvents: %v", err)
	}
	var replayed []string
	sawApproval, sawUserPrompt := false, false
	var approvalTool, approvalAskID string
	var approvalVerdict mecatlv1.ApprovalVerdict
	var firstPrompt string
	for {
		ev, rerr := stream.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv: %v", rerr)
		}
		replayed = append(replayed, ev.GetType())
		if ev.GetType() == "approval" {
			sawApproval = true
			if a := ev.GetApproval(); a != nil {
				approvalVerdict = a.GetVerdict()
				approvalTool = a.GetTool()
				approvalAskID = a.GetAskId()
			}
		}
		if ev.GetType() == "user_prompt" {
			sawUserPrompt = true
			if up := ev.GetUserPrompt(); up != nil && firstPrompt == "" {
				firstPrompt = up.GetText()
			}
		}
	}
	if len(replayed) == 0 {
		t.Fatal("gRPC StreamSessionEvents returned no events")
	}
	if !sawApproval {
		t.Fatalf("gRPC replay MUST include EvApproval (log-only); got: %v", replayed)
	}
	// Strengthened (QA flag): assert the replayed approval carries the PAYLOAD, not
	// just type=="approval" — toProto MUST have projected Verdict/Tool/AskID.
	if approvalVerdict != mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ALWAYS {
		t.Errorf("gRPC replay approval.Verdict = %q, want %q", approvalVerdict, session.VerdictStringAllowAlways)
	}
	if approvalTool != "Write" {
		t.Errorf("gRPC replay approval.Tool = %q, want Write", approvalTool)
	}
	if approvalAskID == "" {
		t.Errorf("gRPC replay approval.AskId must be populated (not stripped to bare type/seq/turn)")
	}
	if !sawUserPrompt {
		t.Fatalf("gRPC replay MUST include EvUserPrompt (log-only); got: %v", replayed)
	}
	if firstPrompt != "go" {
		t.Errorf("gRPC replay user_prompt.Text = %q, want %q (payload must survive toProto)", firstPrompt, "go")
	}
	for _, kind := range replayed {
		if kind == string(session.EvNetworkAttempt) || kind == string(session.EvRequestManifest) {
			t.Fatalf("gRPC replay exposed debugger-only evidence %q", kind)
		}
	}
}

// TestStreamSessionEventsHTTP_SSE replays a fixture session over the HTTP SSE
// surface and asserts the data: frames decode.
func TestStreamSessionEventsHTTP_SSE(t *testing.T) {
	log := memstore.NewEventLog()
	svc, cs := askingEventLogService(t, log)
	gclient, gcleanup := dialGRPC(t, svc)
	driveAskingSessionToCompletion(t, gclient, cs.GetSessionId())
	attempt := session.NetworkAttemptPayload{SessionID: session.SessionID(cs.GetSessionId()), RunSerial: 1, Attempt: 1, MaxAttempts: 1, RetryDisposition: "retryable", StreamProgress: "precommit", Decision: "terminal", SuppressionReason: "attempts_exhausted", FailureClass: "connect"}
	if err := log.Append(context.Background(), session.SessionID(cs.GetSessionId()), session.Event{Type: session.EvNetworkAttempt, NetworkAttempt: &attempt}); err != nil {
		t.Fatal(err)
	}
	gcleanup()

	srv := httptest.NewServer(server.NewHTTPHandler(svc))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v1/sessions/" + cs.GetSessionId() + "/events")
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	frames := decodeSSEFrames(t, body)
	if len(frames) == 0 {
		t.Fatal("no SSE data frames decoded")
	}
	sawApproval, sawUserPrompt := false, false
	var approvalTool, approvalAskID string
	var approvalVerdict mecatlv1.ApprovalVerdict
	var firstPrompt string
	for _, f := range frames {
		var ev mecatlv1.Event
		if err := json.Unmarshal(f, &ev); err != nil {
			t.Fatalf("decode SSE frame: %v (frame=%s)", err, f)
		}
		if ev.GetType() == string(session.EvNetworkAttempt) || ev.GetType() == string(session.EvRequestManifest) {
			t.Fatalf("HTTP SSE replay exposed debugger-only evidence %q", ev.GetType())
		}
		if ev.GetType() == "approval" {
			sawApproval = true
			if a := ev.GetApproval(); a != nil {
				approvalVerdict = a.GetVerdict()
				approvalTool = a.GetTool()
				approvalAskID = a.GetAskId()
			}
		}
		if ev.GetType() == "user_prompt" {
			sawUserPrompt = true
			if up := ev.GetUserPrompt(); up != nil && firstPrompt == "" {
				firstPrompt = up.GetText()
			}
		}
	}
	if !sawApproval {
		t.Fatalf("HTTP SSE replay MUST include EvApproval (log-only); got frames: %d", len(frames))
	}
	if !sawUserPrompt {
		t.Fatalf("HTTP SSE replay MUST include EvUserPrompt (log-only); got frames: %d", len(frames))
	}
	// Strengthened (QA flag): assert the replayed payloads survive toProto, not just
	// the type field — the wire event MUST carry Verdict/Tool/AskID and Text.
	if approvalVerdict != mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ALWAYS {
		t.Errorf("HTTP SSE replay approval.Verdict = %q, want %q", approvalVerdict, session.VerdictStringAllowAlways)
	}
	if approvalTool != "Write" {
		t.Errorf("HTTP SSE replay approval.Tool = %q, want Write", approvalTool)
	}
	if approvalAskID == "" {
		t.Errorf("HTTP SSE replay approval.AskId must be populated (not stripped to bare type/seq/turn)")
	}
	if firstPrompt != "go" {
		t.Errorf("HTTP SSE replay user_prompt.Text = %q, want %q (payload must survive toProto)", firstPrompt, "go")
	}
}

// decodeSSEFrames extracts the JSON payload of each `data: {...}\n\n` frame.
func decodeSSEFrames(t *testing.T, body []byte) [][]byte {
	t.Helper()
	var frames [][]byte
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		frames = append(frames, payload)
	}
	return frames
}

// failingListStore wraps a SessionStore, implementing port.PrunableStore with an
// injectable List error. Save/Load/Delete delegate to the inner store so the
// service's per-row Load path still works when List succeeds. It is the fixture
// for the ListSessions error-propagation tests: a List returning a NON-
// ErrPruneUnsupported error must surface as ErrInternal (never a bare error).
type failingListStore struct {
	port.SessionStore
	listErr error
}

func (f *failingListStore) List(_ context.Context) ([]port.StoredSession, error) {
	return nil, f.listErr
}

func (f *failingListStore) PageSessionMetadata(context.Context, port.SessionMetadataPageRequest) (port.SessionMetadataPage, error) {
	return port.SessionMetadataPage{}, f.listErr
}

func (f *failingListStore) Delete(ctx context.Context, id session.SessionID) error {
	if ps, ok := f.SessionStore.(port.PrunableStore); ok {
		return ps.Delete(ctx, id)
	}
	return nil
}

// listSessionsServiceOverStore builds a Service over the supplied store (a peer
// of listSessionsService, so the failing-PrunableStore wrapper can be wired
// in).
func listSessionsServiceOverStore(t *testing.T, store port.SessionStore) *server.Service {
	t.Helper()
	llm := mockllm.New(mockllm.TextTurn("hi"))
	engine := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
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

// TestListSessionsMapsListErrorToErrInternal asserts a PrunableStore whose List
// returns a NON-ErrPruneUnsupported error surfaces as ErrInternal at the Service
// layer (and is NOT swallowed as an empty slice the way ErrPruneUnsupported is).
func TestListSessionsMapsListErrorToErrInternal(t *testing.T) {
	// memstore implements PrunableStore; wrap it so List returns an infra error.
	inner := memstore.New()
	svc := listSessionsServiceOverStore(t, &failingListStore{
		SessionStore: inner,
		listErr:      errors.New("simulated infra failure: disk unreachable"),
	})
	rows, err := svc.ListSessions(context.Background())
	if !errors.Is(err, server.ErrInternal) {
		t.Fatalf("err = %v, want ErrInternal (a non-ErrPruneUnsupported list error)", err)
	}
	if rows != nil {
		t.Fatalf("ListSessions rows = %v, want nil on error", rows)
	}
}

// TestListSessionsErrPruneUnsupportedStillEmpty asserts the ErrPruneUnsupported
// branch still degrades to an empty slice (the error-propagation guard must not
// regress the sticky-disable behaviour).
func TestListSessionsErrPruneUnsupportedStillEmpty(t *testing.T) {
	inner := memstore.New()
	svc := listSessionsServiceOverStore(t, &failingListStore{
		SessionStore: inner,
		listErr:      port.ErrPruneUnsupported,
	})
	rows, err := svc.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ErrPruneUnsupported must degrade to nil err, got %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("ErrPruneUnsupported must yield 0 rows, got %d", len(rows))
	}
}

// TestListSessionsGRPCMapsListErrorToInternal asserts the gRPC wire maps a List
// error to codes.Internal (the wire-level mapping of ErrInternal).
func TestListSessionsGRPCMapsListErrorToInternal(t *testing.T) {
	inner := memstore.New()
	svc := listSessionsServiceOverStore(t, &failingListStore{
		SessionStore: inner,
		listErr:      errors.New("simulated infra failure"),
	})
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()

	_, err := client.ListSessions(context.Background(), &mecatlv1.ListSessionsRequest{})
	if status.Code(err) != codes.Internal {
		t.Fatalf("status = %v, want codes.Internal (ErrInternal wire mapping)", status.Code(err))
	}
}

// TestListSessionsHTTPMapsListErrorTo500 asserts the HTTP wire maps a List error
// to 500 (the wire-level mapping of ErrInternal).
func TestListSessionsHTTPMapsListErrorTo500(t *testing.T) {
	inner := memstore.New()
	svc := listSessionsServiceOverStore(t, &failingListStore{
		SessionStore: inner,
		listErr:      errors.New("simulated infra failure"),
	})
	srv := httptest.NewServer(server.NewHTTPHandler(svc))
	defer srv.Close()
	if code := httpGet(t, srv, "/v1/sessions", nil); code != http.StatusInternalServerError {
		t.Fatalf("GET /v1/sessions status = %d, want 500 (ErrInternal → Internal Server Error)", code)
	}
}

type corruptSessionIDStore struct {
	port.SessionStore
	sess *session.Session
}

func (s *corruptSessionIDStore) Load(context.Context, session.SessionID) (*session.Session, error) {
	return s.sess, nil
}

// TestGetSessionRejectsInvalidUTF8IDBeforeProtoMapping pins opaque identity:
// malformed persisted bytes must not be repaired into a different clipboard handle.
func TestGetSessionRejectsInvalidUTF8IDBeforeProtoMapping(t *testing.T) {
	inner := memstore.New()
	corrupt := session.New("bad\xffid", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	svc := listSessionsServiceOverStore(t, &corruptSessionIDStore{SessionStore: inner, sess: corrupt})

	if _, err := svc.GetSession(context.Background(), "lookup-id"); !errors.Is(err, server.ErrInternal) {
		t.Fatalf("GetSession invalid UTF-8 id error = %v, want ErrInternal", err)
	}
}
