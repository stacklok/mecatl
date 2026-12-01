package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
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
// "toolu_now", and whose event log keeps two compaction archives: the first
// holds the call "toolu_compacted", which compaction removed from the
// transcript, and the second, later one does not.
type pointFixture struct {
	svc  *server.Service
	sess *session.Session
	ctx  context.Context
}

// The event logs a pointFixture can have.
type pointLog int

const (
	noEventLog     pointLog = iota
	sessionLog              // the store's own log, deleted with the session
	independentLog          // a log that outlives its sessions
	failingLog              // the store's own log, failing to read
)

// otherIncarnation is a well-formed incarnation no fixture session has.
var otherIncarnation = session.NewIncarnationID()

func newPointFixture(t *testing.T, logKind pointLog) pointFixture {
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
	switch logKind {
	case sessionLog, independentLog:
		mem := memstore.NewEventLog()
		later := append(append([]session.Message{}, current...), session.NewUserMessage("and again"))
		for _, ev := range []session.Event{
			{Type: session.EvUserPrompt, Text: "look it up"},
			{Type: session.EvCompactionArchive, CompactionArchive: &session.CompactionArchivePayload{Replaced: archived}},
			{Type: session.EvUserPrompt, Text: "and again"},
			{Type: session.EvCompactionArchive, CompactionArchive: &session.CompactionArchivePayload{Replaced: later}},
		} {
			if err := mem.Append(ctx, sess.ID, ev); err != nil {
				t.Fatal(err)
			}
		}
		log = mem
	case failingLog:
		log = brokenActivityLog{reads: &atomic.Int32{}}
	}
	var sessionStore port.SessionStore = store
	if logKind == sessionLog || logKind == failingLog {
		own := &ownLogStore{Store: store, EventLog: log}
		sessionStore, log = own, own
	}
	svc, err := newPlacementTestService(server.Config{
		Engine:            agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Model: "test"}),
		Store:             sessionStore,
		EventLog:          log,
		OwnershipEnforced: true,
		Diagnostics:       &recordingDiagnostics{},
		Now:               func() time.Time { return time.Unix(1, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return pointFixture{svc: svc, sess: sess, ctx: session.WithPrincipal(ctx, pointAlice)}
}

// TestATranscriptReferenceLeadsToItsPoint pins where an audit record's
// reference leads: the message that made the call, in the transcript or in
// the compaction archive that removed it; nowhere, said so, when neither
// keeps it; and to no conversation when the session has another incarnation.
func TestATranscriptReferenceLeadsToItsPoint(t *testing.T) {
	for name, tc := range map[string]struct {
		eventLog      pointLog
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
		"compacted, in the earlier of two archives": {
			eventLog: sessionLog, ref: server.TranscriptReference{ToolCallID: "toolu_compacted"},
			status: server.PointInCompactionArchive, text: "searching earlier", messages: 3, archivedIndex: true,
		},
		"compacted, no event log": {
			ref: server.TranscriptReference{ToolCallID: "toolu_compacted"}, status: server.PointNotKept, messages: 3,
		},
		// An archive in a log that outlives its sessions may be a deleted
		// session's, saved again under the same ID, so it is not followed.
		"compacted, event log independent of the store": {
			eventLog: independentLog, ref: server.TranscriptReference{ToolCallID: "toolu_compacted"}, status: server.PointNotKept, messages: 3,
		},
		"never made": {
			eventLog: sessionLog, ref: server.TranscriptReference{ToolCallID: "toolu_other"}, status: server.PointNotKept, messages: 3,
		},
		"another incarnation": {
			eventLog: sessionLog, ref: server.TranscriptReference{Incarnation: otherIncarnation, ToolCallID: "toolu_compacted"}, status: server.PointOtherIncarnation,
		},
		"another incarnation, no call": {
			ref: server.TranscriptReference{Incarnation: otherIncarnation}, status: server.PointOtherIncarnation,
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

// TestAFailedArchiveReadIsNotNotKept pins that an event log that fails to
// read fails a reference read, so the caller retries, rather than answering
// not_kept, which says the call is gone. A call the transcript holds fails
// too: without the archives, the server cannot tell that no other call used
// its ID. A read without a reference does not read the archives.
func TestAFailedArchiveReadIsNotNotKept(t *testing.T) {
	f := newPointFixture(t, failingLog)
	for _, call := range []session.ToolCallID{"toolu_compacted", "toolu_now"} {
		got, err := f.svc.GetTranscript(f.ctx, f.sess.ID, server.TranscriptReference{ToolCallID: call})
		if got != nil || !errors.Is(err, server.ErrInternal) {
			t.Fatalf("read of %s with a failing event log = (%+v, %v), want an internal error", call, got, err)
		}
	}
	if got, err := f.svc.GetTranscript(f.ctx, f.sess.ID, server.TranscriptReference{}); err != nil || len(got.Messages) != 3 {
		t.Fatalf("read without a reference = (%+v, %v), want the transcript", got, err)
	}
}

// ownLogStore is a session store that is its own event log, as the JSONL and
// Redis stores are, so the server follows the compaction archives in it.
// While failLoads is set, every Load fails.
type ownLogStore struct {
	*memstore.Store
	port.EventLog
	failLoads atomic.Bool
}

func (s *ownLogStore) Load(ctx context.Context, id session.SessionID) (*session.Session, error) {
	if s.failLoads.Load() {
		return nil, errors.New("session store unavailable")
	}
	return s.Store.Load(ctx, id)
}

// newArchivedPointService is Alice's session "pointed" whose transcript is
// current and whose store is its own event log, holding a compaction archive
// of each of archives. wrap, when set, wraps that log.
func newArchivedPointService(t *testing.T, current []session.Message, archives [][]session.Message, wrap func(*ownLogStore, port.EventLog) port.EventLog) pointFixture {
	t.Helper()
	ctx := context.Background()
	store := memstore.New()
	sess := session.New("pointed", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := sess.RestoreLabels(pointAlice, session.Authority{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.SeedHistory(current); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, sess); err != nil {
		t.Fatal(err)
	}
	mem := memstore.NewEventLog()
	for _, replaced := range archives {
		if err := mem.Append(ctx, sess.ID, session.Event{Type: session.EvCompactionArchive, CompactionArchive: &session.CompactionArchivePayload{Replaced: replaced}}); err != nil {
			t.Fatal(err)
		}
	}
	own := &ownLogStore{Store: store, EventLog: mem}
	if wrap != nil {
		own.EventLog = wrap(own, mem)
	}
	svc, err := newPlacementTestService(server.Config{
		Engine:            agent.NewEngine(agent.Deps{LLM: mockllm.New(), Catalog: tool.NewCatalog(), Model: "test"}),
		Store:             own,
		EventLog:          own,
		OwnershipEnforced: true,
		Diagnostics:       &recordingDiagnostics{},
		Now:               func() time.Time { return time.Unix(1, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return pointFixture{svc: svc, sess: sess, ctx: session.WithPrincipal(ctx, pointAlice)}
}

// argsTurn is callTurn with the call's arguments.
func argsTurn(id session.ToolCallID, text, args string) []session.Message {
	turn := callTurn(id, text)
	turn[0].ToolCalls[0].Args = json.RawMessage(args)
	return turn
}

// TestARepeatedToolCallIDIsAmbiguous pins that a reference whose tool-call
// ID more than one call used names none of them, while the same call seen
// in the transcript and in an archive of the history before it is one call.
func TestARepeatedToolCallIDIsAmbiguous(t *testing.T) {
	prompt := []session.Message{session.NewUserMessage("look it up")}
	cat := func(parts ...[]session.Message) []session.Message {
		var all []session.Message
		for _, p := range parts {
			all = append(all, p...)
		}
		return all
	}
	for name, tc := range map[string]struct {
		current  []session.Message
		archives [][]session.Message
		status   string
		index    int
	}{
		"twice in the transcript": {
			current: cat(prompt, argsTurn("toolu_x", "first", `{"q":"a"}`), argsTurn("toolu_x", "second", `{"q":"b"}`)),
			status:  server.PointAmbiguous,
		},
		// The same name and arguments: only the count of messages tells the
		// two calls apart.
		"twice in the transcript, as the same call": {
			current: cat(prompt, argsTurn("toolu_x", "first", `{"q":"a"}`), argsTurn("toolu_x", "second", `{"q":"a"}`)),
			status:  server.PointAmbiguous,
		},
		"twice in one archive": {
			current:  cat(prompt, callTurn("toolu_now", "now")),
			archives: [][]session.Message{cat(prompt, argsTurn("toolu_x", "first", `{"q":"a"}`), argsTurn("toolu_x", "second", `{"q":"a"}`))},
			status:   server.PointAmbiguous,
		},
		// A live call with the same ID as a different, compacted one must
		// not hide it.
		"in the transcript and, as another call, in an archive": {
			current:  cat(prompt, argsTurn("toolu_x", "later", `{"q":"b"}`)),
			archives: [][]session.Message{cat(prompt, argsTurn("toolu_x", "earlier", `{"q":"a"}`))},
			status:   server.PointAmbiguous,
		},
		// Compaction keeps a tail, and its archive holds the whole history
		// it replaced, so the kept call is in both: one call.
		"in the transcript and, as the same call, in an archive": {
			current:  cat(prompt, argsTurn("toolu_x", "kept", `{"q": "a"}`)),
			archives: [][]session.Message{cat(prompt, argsTurn("toolu_x", "kept", `{"q":"a"}`))},
			status:   server.PointInTranscript, index: 1,
		},
		"in two archives, as the same call": {
			current: cat(prompt, callTurn("toolu_now", "now")),
			archives: [][]session.Message{
				cat(prompt, argsTurn("toolu_x", "kept", `{"q":"a"}`)),
				cat(prompt, argsTurn("toolu_x", "kept", `{"q":"a"}`), prompt),
			},
			status: server.PointInCompactionArchive, index: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newArchivedPointService(t, tc.current, tc.archives, nil)
			got, err := f.svc.GetTranscript(f.ctx, f.sess.ID, server.TranscriptReference{Incarnation: f.sess.Incarnation(), ToolCallID: "toolu_x"})
			if err != nil {
				t.Fatal(err)
			}
			if p := got.Point; p == nil || p.Status != tc.status || p.MessageIndex != tc.index {
				t.Fatalf("point = %+v, want %s at %d", p, tc.status, tc.index)
			}
		})
	}
}

// recreatingLog deletes the session, and saves a new one under its ID when
// recreate is set, as a read of its log begins: the race between a
// transcript read and a delete.
type recreatingLog struct {
	port.EventLog
	store    *memstore.Store
	recreate bool
}

func (l recreatingLog) Read(ctx context.Context, id session.SessionID) iter.Seq2[session.Event, error] {
	if err := l.store.Delete(ctx, id); err != nil {
		panic(err)
	}
	if l.recreate {
		again := session.New(id, session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(2, 0))
		if err := again.RestoreLabels(pointAlice, session.Authority{}); err != nil {
			panic(err)
		}
		if err := l.store.Save(ctx, again); err != nil {
			panic(err)
		}
	}
	return l.EventLog.Read(ctx, id)
}

// TestAnArchiveReadRacingADeleteShowsNoOtherConversation pins that the
// archives, read by session ID after the incarnation was checked, never
// answer for a session deleted, or deleted and created again, meanwhile.
func TestAnArchiveReadRacingADeleteShowsNoOtherConversation(t *testing.T) {
	current := append([]session.Message{session.NewUserMessage("now")}, callTurn("toolu_now", "now")...)
	archive := append([]session.Message{session.NewUserMessage("look it up")}, callTurn("toolu_compacted", "earlier")...)
	for _, recreate := range []bool{false, true} {
		f := newArchivedPointService(t, current, [][]session.Message{archive}, func(own *ownLogStore, log port.EventLog) port.EventLog {
			return recreatingLog{EventLog: log, store: own.Store, recreate: recreate}
		})
		got, err := f.svc.GetTranscript(f.ctx, f.sess.ID, server.TranscriptReference{Incarnation: f.sess.Incarnation(), ToolCallID: "toolu_compacted"})
		if !recreate {
			if got != nil || !errors.Is(err, server.ErrNotFound) {
				t.Fatalf("read racing a delete = (%+v, %v), want not found", got, err)
			}
			continue
		}
		if err != nil || got.Point == nil || got.Point.Status != server.PointOtherIncarnation || len(got.Messages) != 0 || got.Point.ArchivedMessages != nil {
			t.Fatalf("read racing a delete and re-creation = (%+v, %v), want another incarnation and no conversation", got, err)
		}
	}
}

// failingReloadLog makes the store's loads fail as a read of its archives
// begins, so the reload after the archives fails.
type failingReloadLog struct {
	port.EventLog
	own *ownLogStore
}

func (l failingReloadLog) Read(ctx context.Context, id session.SessionID) iter.Seq2[session.Event, error] {
	l.own.failLoads.Store(true)
	return l.EventLog.Read(ctx, id)
}

// TestAFailedReloadAnswersAsTheFirstLoadWould pins that the reload after the
// archives is the same ownership-checked load as the first: when ownership is
// enforced, a failed load is absence-shaped, so the read is not found rather
// than an answer about a session it could not load.
func TestAFailedReloadAnswersAsTheFirstLoadWould(t *testing.T) {
	current := append([]session.Message{session.NewUserMessage("now")}, callTurn("toolu_now", "now")...)
	f := newArchivedPointService(t, current, nil, func(own *ownLogStore, log port.EventLog) port.EventLog {
		return failingReloadLog{EventLog: log, own: own}
	})
	got, err := f.svc.GetTranscript(f.ctx, f.sess.ID, server.TranscriptReference{Incarnation: f.sess.Incarnation(), ToolCallID: "toolu_now"})
	if got != nil || !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("read whose reload failed = (%+v, %v), want not found", got, err)
	}
}

// valueLog is an event log and session store of an uncomparable value type.
type valueLog struct {
	port.SessionStore
	port.EventLog
	_ []int
}

// TestOnlyAStoreThatIsItsOwnLogDeletesItsArchives pins when the server
// follows compaction archives: only when the event log is the session store
// itself. The in-memory store's sibling log, a log apart from the store, and
// no log are not deleted with a session.
func TestOnlyAStoreThatIsItsOwnLogDeletesItsArchives(t *testing.T) {
	store := memstore.New()
	own := &ownLogStore{Store: store, EventLog: memstore.NewEventLog()}
	other := &ownLogStore{Store: memstore.New(), EventLog: memstore.NewEventLog()}
	value := valueLog{SessionStore: store, EventLog: memstore.NewEventLog()}
	for name, tc := range map[string]struct {
		store port.SessionStore
		log   port.EventLog
		want  bool
	}{
		"its own log":               {store: own, log: own, want: true},
		"the in-memory sibling log": {store: store, log: memstore.NewEventLog()},
		"another store's own log":   {store: own, log: other},
		"no log":                    {store: own},
		"an uncomparable value as both, no panic": {store: value, log: value},
	} {
		if got := server.EventLogDeletedWithSession(tc.store, tc.log); got != tc.want {
			t.Errorf("%s: EventLogDeletedWithSession = %v, want %v", name, got, tc.want)
		}
	}
}

// TestATranscriptReferenceDoesNotWidenAccess pins that a reference opens
// nothing the session's owner could not: Bob gets not found, as without one.
func TestATranscriptReferenceDoesNotWidenAccess(t *testing.T) {
	f := newPointFixture(t, sessionLog)
	for _, ref := range []server.TranscriptReference{
		{ToolCallID: "toolu_now"},
		{ToolCallID: "toolu_compacted"},
		{Incarnation: f.sess.Incarnation(), ToolCallID: "toolu_now"},
		{Incarnation: otherIncarnation},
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
	f := newPointFixture(t, sessionLog)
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
		{SessionId: string(f.sess.ID), Incarnation: "inc_earlier", ToolCallId: "toolu_now"},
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
	resp := get("incarnation=" + string(otherIncarnation) + "&tool_call_id=toolu_now")
	defer resp.Body.Close()
	var body mecatlv1.GetSessionTranscriptResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || body.GetPoint().GetStatus() != server.PointOtherIncarnation || len(body.GetMessages()) != 0 {
		t.Fatalf("HTTP point = %d %+v", resp.StatusCode, &body)
	}
	for _, query := range []string{
		"incarnation=" + string(f.sess.Incarnation()) + "&tool_call_id=toolu%01",
		"tool_call_id=toolu_now",
		"incarnation=inc_earlier",
		// A pair that does not decode is not an absent reference.
		"incarnation=%zz&tool_call_id=toolu_now",
		"incarnation=%zz",
	} {
		bad := get(query)
		_ = bad.Body.Close()
		if bad.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTP %s = %d, want 400", query, bad.StatusCode)
		}
	}
	// A query that does not decode but names no reference parameter is
	// answered as it was before the route took a reference.
	for _, query := range []string{"x=%zz", "a=1;b=2"} {
		other := get(query)
		_ = other.Body.Close()
		if other.StatusCode != http.StatusOK {
			t.Fatalf("HTTP %s = %d, want 200", query, other.StatusCode)
		}
	}
}

// TestAScheduledRunsTranscriptPointIsItsOwnersOnly pins that a scheduled
// run's transcript, which an unattended call's records reference, opens at
// its point for the schedule's owner and for no one else.
func TestAScheduledRunsTranscriptPointIsItsOwnersOnly(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	sess, err := session.NewScheduled("sched--nightly-1", session.ModeDefault,
		session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0), "nightly", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RestoreLabels(pointAlice, session.Authority{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.SeedHistory(append([]session.Message{session.NewUserMessage("review the queue")}, callTurn("toolu_sched", "checking")...)); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, sess); err != nil {
		t.Fatal(err)
	}
	svc := newTranscriptService(t, store, nil, true, &atomic.Int32{}, nil)
	ref := server.TranscriptReference{Incarnation: sess.Incarnation(), ToolCallID: "toolu_sched"}

	got, err := svc.GetTranscript(session.WithPrincipal(ctx, pointAlice), sess.ID, ref)
	if err != nil || got.Point == nil || got.Point.Status != server.PointInTranscript || got.Kind != session.SessionKindScheduled {
		t.Fatalf("Alice's read of her scheduled run's point = (%+v, %v)", got, err)
	}
	if got, err := svc.GetTranscript(session.WithPrincipal(ctx, pointBob), sess.ID, ref); got != nil || !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("Bob's read of Alice's scheduled run's point = (%+v, %v), want not found", got, err)
	}
}
