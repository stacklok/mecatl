package app

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"google.golang.org/grpc"

	"github.com/stacklok/mecatl/adapters/grpcdriver"
	"github.com/stacklok/mecatl/adapters/jsonlstore"
	driverv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/driver/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// TestTheComposedStoresDeleteTheirArchivesWithTheirSessions pins which store
// and event log pairs buildStore composes follow compaction archives: the
// JSONL and Redis stores, which are their own log, and not the in-memory
// store's sibling log, a log behind --event-log-url, or a session-store driver
// with no log.
func TestTheComposedStoresDeleteTheirArchivesWithTheirSessions(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	defer mr.Close()
	for name, tc := range map[string]struct {
		cfg  func() Config
		want bool
	}{
		"in-memory store":                {cfg: func() Config { return Config{} }},
		"in-memory store, event log URL": {cfg: func() Config { return Config{EventLogURL: "127.0.0.1:7444"} }},
		"jsonl store":                    {cfg: func() Config { return Config{StoreDir: t.TempDir()} }, want: true},
		"jsonl store, event log URL":     {cfg: func() Config { return Config{StoreDir: t.TempDir(), EventLogURL: "127.0.0.1:7444"} }},
		"redis store":                    {cfg: func() Config { return Config{RedisURL: mr.Addr(), RedisAllowPlaintext: true} }, want: true},
		"session-store driver":           {cfg: func() Config { return Config{SessionStoreURL: startSessionStoreDriver(t, memstore.New())} }},
	} {
		t.Run(name, func(t *testing.T) {
			st, eventLog, closeFn, err := buildStore(tc.cfg())
			if err != nil {
				t.Fatalf("buildStore: %v", err)
			}
			defer closeFn()
			if got := server.EventLogDeletedWithSession(st, eventLog); got != tc.want {
				t.Fatalf("EventLogDeletedWithSession(%T, %T) = %v, want %v", st, eventLog, got, tc.want)
			}
		})
	}
}

// archiveOwner owns the session the real-build archive test reads.
var archiveOwner = &session.Principal{Issuer: "https://idp.example", Subject: "alice", GrantType: session.GrantTypeUser}

// archivedCallEvent is a compaction archive whose replaced history made the
// call "toolu_compacted".
func archivedCallEvent() session.Event {
	return session.Event{Type: session.EvCompactionArchive, CompactionArchive: &session.CompactionArchivePayload{Replaced: []session.Message{
		session.NewUserMessage("look it up"),
		session.NewAssistantMessage("searching earlier", "", []session.ToolCall{{ID: "toolu_compacted", Name: "gateway.search"}}),
		session.NewToolMessage(session.ToolResult{CallID: "toolu_compacted", Content: "found"}),
	}}}
}

// startEventLogDriver serves log as an EventLogService driver and returns its
// address.
func startEventLogDriver(t *testing.T, log port.EventLog) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	driverv1.RegisterEventLogServiceServer(gs, grpcdriver.NewEventLogServer(log))
	go func() { _ = gs.Serve(listener) }()
	t.Cleanup(func() { gs.Stop(); _ = listener.Close() })
	return listener.Addr().String()
}

// TestABuildFollowsArchivesOnlyInAStoreThatIsItsOwnLog reads a transcript
// through a real Build's service at a call compaction removed. With a JSONL
// store, its own log, the read finds the call in the archive. With the same
// archive in a log behind --event-log-url, which outlives its sessions, the
// read does not follow it.
func TestABuildFollowsArchivesOnlyInAStoreThatIsItsOwnLog(t *testing.T) {
	for name, tc := range map[string]struct {
		separateLog bool
		want        string
	}{
		"jsonl store":                {want: server.PointInCompactionArchive},
		"jsonl store, event log URL": {separateLog: true, want: server.PointNotKept},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			seed, err := jsonlstore.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			sess := session.New("archived", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
			if err := sess.RestoreLabels(archiveOwner, session.Authority{}); err != nil {
				t.Fatal(err)
			}
			if err := sess.SeedHistory([]session.Message{session.NewUserMessage("Summary of earlier conversation")}); err != nil {
				t.Fatal(err)
			}
			if err := seed.Save(ctx, sess); err != nil {
				t.Fatal(err)
			}
			cfg := Config{StoreDir: dir, UseMock: true, NoSoul: true, Workspace: t.TempDir()}
			if tc.separateLog {
				log := memstore.NewEventLog()
				if err := log.Append(ctx, sess.ID, archivedCallEvent()); err != nil {
					t.Fatal(err)
				}
				cfg.EventLogURL = startEventLogDriver(t, log)
			} else if err := seed.Append(ctx, sess.ID, archivedCallEvent()); err != nil {
				t.Fatal(err)
			}

			built, err := buildIsolated(t, ctx, cfg)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			defer built.Close()
			got, err := built.Service.GetTranscript(session.WithPrincipal(ctx, archiveOwner), sess.ID,
				server.TranscriptReference{Incarnation: sess.Incarnation(), ToolCallID: "toolu_compacted"})
			if err != nil {
				t.Fatalf("GetTranscript: %v", err)
			}
			if got.Point == nil || got.Point.Status != tc.want {
				t.Fatalf("point = %+v, want %s", got.Point, tc.want)
			}
		})
	}
}
