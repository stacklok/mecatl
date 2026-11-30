package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

var (
	pointAlice = &session.Principal{Issuer: "https://idp.example", Subject: "alice", GrantType: session.GrantTypeUser}
	pointBob   = &session.Principal{Issuer: "https://idp.example", Subject: "bob", GrantType: session.GrantTypeUser}
)

// callTurn is one tool call and its result, as the model and the tool left
// them in the conversation.
func callTurn(id session.ToolCallID, text string) []session.Message {
	return []session.Message{
		session.NewAssistantMessage(text, "", []session.ToolCall{{ID: id, Name: "gateway.search"}}),
		session.NewToolMessage(session.ToolResult{CallID: id, Content: "found"}),
	}
}

// pointFixture is Alice's session whose current transcript holds the call
// "toolu_now", and whose event log keeps one compaction archive holding the
// call "toolu_compacted", which compaction removed from the transcript.
type pointFixture struct {
	svc  *server.Service
	sess *session.Session
	ctx  context.Context
}

func newPointFixture(t *testing.T, eventLog bool) pointFixture {
	t.Helper()
	ctx := context.Background()
	store := memstore.New()
	sess := session.New("pointed", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := sess.RestoreLabels(pointAlice, session.Authority{}); err != nil {
		t.Fatal(err)
	}
	archived := append([]session.Message{session.NewUserMessage("look it up")}, callTurn("toolu_compacted", "searching earlier")...)
	current := append([]session.Message{session.NewUserMessage("Summary of earlier conversation")}, callTurn("toolu_now", "searching again")...)
	if err := sess.SeedHistory(current); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, sess); err != nil {
		t.Fatal(err)
	}
	var log port.EventLog
	if eventLog {
		mem := memstore.NewEventLog()
		if err := mem.Append(ctx, sess.ID, session.Event{Type: session.EvUserPrompt, Text: "look it up"}); err != nil {
			t.Fatal(err)
		}
		if err := mem.Append(ctx, sess.ID, session.Event{
			Type: session.EvCompactionArchive, CompactionArchive: &session.CompactionArchivePayload{Replaced: archived},
		}); err != nil {
			t.Fatal(err)
		}
		log = mem
	}
	svc := newTranscriptService(t, store, log, true, &atomic.Int32{}, nil)
	return pointFixture{svc: svc, sess: sess, ctx: session.WithPrincipal(ctx, pointAlice)}
}

// TestATranscriptReferenceLeadsToItsPoint pins where an audit record's
// reference leads: the message that made the call, in the transcript or in
// the compaction archive that removed it; nowhere, said so, when neither
// keeps it; and to no conversation when the session has another incarnation.
func TestATranscriptReferenceLeadsToItsPoint(t *testing.T) {
	for name, tc := range map[string]struct {
		eventLog      bool
		ref           server.TranscriptReference
		status, text  string
		messages      int
		archivedIndex bool
	}{
		"in the transcript": {
			ref: server.TranscriptReference{ToolCallID: "toolu_now"}, status: server.PointInTranscript, text: "searching again", messages: 3,
		},
		"in the transcript, same incarnation": {
			ref: server.TranscriptReference{Incarnation: "<current>", ToolCallID: "toolu_now"}, status: server.PointInTranscript, text: "searching again", messages: 3,
		},
		"compacted, in the archive": {
			eventLog: true, ref: server.TranscriptReference{ToolCallID: "toolu_compacted"},
			status: server.PointInCompactionArchive, text: "searching earlier", messages: 3, archivedIndex: true,
		},
		"compacted, no event log": {
			ref: server.TranscriptReference{ToolCallID: "toolu_compacted"}, status: server.PointNotKept, messages: 3,
		},
		"never made": {
			eventLog: true, ref: server.TranscriptReference{ToolCallID: "toolu_other"}, status: server.PointNotKept, messages: 3,
		},
		"another incarnation": {
			eventLog: true, ref: server.TranscriptReference{Incarnation: "inc_earlier", ToolCallID: "toolu_now"}, status: server.PointOtherIncarnation,
		},
		"another incarnation, no call": {
			ref: server.TranscriptReference{Incarnation: "inc_earlier"}, status: server.PointOtherIncarnation,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPointFixture(t, tc.eventLog)
			if tc.ref.Incarnation == "<current>" {
				tc.ref.Incarnation = f.sess.Incarnation()
			}
			got, err := f.svc.GetTranscript(f.ctx, f.sess.ID, tc.ref)
			if err != nil {
				t.Fatal(err)
			}
			p := got.Point
			if p == nil || p.Status != tc.status || p.ToolCallID != tc.ref.ToolCallID || len(got.Messages) != tc.messages {
				t.Fatalf("point = %+v with %d messages, want %s with %d", p, len(got.Messages), tc.status, tc.messages)
			}
			if tc.status == server.PointOtherIncarnation && (got.Complete || got.Kind != "" || p.ArchivedMessages != nil) {
				t.Fatalf("another incarnation's transcript shows %+v", got)
			}
			if tc.text == "" {
				return
			}
			from := got.Messages
			if tc.archivedIndex {
				from = p.ArchivedMessages
			}
			if p.MessageIndex >= len(from) || from[p.MessageIndex].Text != tc.text {
				t.Fatalf("point %d does not name the message that made the call (%+v)", p.MessageIndex, from)
			}
		})
	}
}

// TestATranscriptReferenceDoesNotWidenAccess pins that a reference opens
// nothing the session's owner could not: Bob gets not found, as without one.
func TestATranscriptReferenceDoesNotWidenAccess(t *testing.T) {
	f := newPointFixture(t, true)
	for _, ref := range []server.TranscriptReference{
		{ToolCallID: "toolu_now"},
		{ToolCallID: "toolu_compacted"},
		{Incarnation: f.sess.Incarnation(), ToolCallID: "toolu_now"},
		{Incarnation: "inc_earlier"},
	} {
		got, err := f.svc.GetTranscript(session.WithPrincipal(context.Background(), pointBob), f.sess.ID, ref)
		if got != nil || !errors.Is(err, server.ErrNotFound) {
			t.Fatalf("Bob's read with %+v = (%+v, %v), want not found", ref, got, err)
		}
	}
}

// TestATranscriptPointOnBothTransports pins that gRPC and HTTP take the same
// reference, answer with the same point, and refuse a malformed one.
func TestATranscriptPointOnBothTransports(t *testing.T) {
	f := newPointFixture(t, true)
	grpcResp, err := server.NewHarnessServer(f.svc).GetSessionTranscript(f.ctx, &mecatlv1.GetSessionTranscriptRequest{
		SessionId: string(f.sess.ID), Incarnation: string(f.sess.Incarnation()), ToolCallId: "toolu_compacted",
	})
	if err != nil {
		t.Fatal(err)
	}
	p := grpcResp.GetPoint()
	if p.GetStatus() != server.PointInCompactionArchive || p.GetToolCallId() != "toolu_compacted" ||
		p.GetArchivedMessages()[p.GetMessageIndex()].GetToolCalls()[0].GetId() != "toolu_compacted" {
		t.Fatalf("gRPC point = %+v", p)
	}
	for _, req := range []*mecatlv1.GetSessionTranscriptRequest{
		{SessionId: string(f.sess.ID), Incarnation: string(f.sess.Incarnation()), ToolCallId: "toolu now"},
		// A tool call ID alone could match a conversation saved later
		// under the same session ID.
		{SessionId: string(f.sess.ID), ToolCallId: "toolu_now"},
	} {
		if _, err := server.NewHarnessServer(f.svc).GetSessionTranscript(f.ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("gRPC %+v = %v, want InvalidArgument", req, err)
		}
	}

	handler := server.NewHTTPHandler(f.svc)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(session.WithPrincipal(r.Context(), pointAlice)))
	}))
	defer httpServer.Close()
	get := func(query string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, httpServer.URL+"/v1/sessions/"+string(f.sess.ID)+"/transcript?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := get("incarnation=inc_earlier&tool_call_id=toolu_now")
	defer resp.Body.Close()
	var body mecatlv1.GetSessionTranscriptResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || body.GetPoint().GetStatus() != server.PointOtherIncarnation || len(body.GetMessages()) != 0 {
		t.Fatalf("HTTP point = %d %+v", resp.StatusCode, &body)
	}
	for _, query := range []string{"incarnation=inc_earlier&tool_call_id=toolu%01", "tool_call_id=toolu_now"} {
		bad := get(query)
		_ = bad.Body.Close()
		if bad.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP %s = %d, want 400", query, bad.StatusCode)
		}
	}
}
