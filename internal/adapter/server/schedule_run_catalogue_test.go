package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/localauthority"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// scheduledTool is a gateway tool of a scheduled run's catalogue. Its
// call, when lapse is set, reports a lapse as the gateway call does when it
// is answered with connection_required.
type scheduledTool struct {
	name  string
	lapse func(context.Context, error)
}

func (t scheduledTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: t.name, Description: t.name, Schema: json.RawMessage(`{"type":"object"}`)}
}
func (scheduledTool) ReadOnly() bool { return false }
func (t scheduledTool) Execute(ctx context.Context, call session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	if t.lapse != nil {
		lapsed, _, _ := strings.Cut(strings.TrimPrefix(t.name, "mcp__"), "__")
		t.lapse(ctx, &brokercontract.ScheduledRunLapse{Server: lapsed, Err: fmt.Errorf("%w: connection_required", brokercontract.ErrScheduledRunLapsed)})
		if err := ctx.Err(); err != nil {
			return session.ToolResult{}, err
		}
	}
	return session.ToolResult{CallID: call.ID, Content: "called " + t.name}, nil
}

// scheduledAttachment is an MCP broker attachment whose catalogue starts as
// the static declaration of a gateway route and is replaced by what its
// scheduled run's listing installs: the tool list's tools of the servers
// listed. After the install, its live catalogue advances by a tool the
// installed snapshot lacks, as a remote attachment may.
type scheduledAttachment struct {
	brokercontract.Attachment
	broker *scheduledBroker
}

func (*scheduledAttachment) Binding() session.ExternalBinding { return "binding" }
func (*scheduledAttachment) Commit(context.Context) error     { return nil }
func (*scheduledAttachment) Abort(context.Context) error      { return nil }
func (*scheduledAttachment) CallMcpWithQueryTool() tool.Tool  { return nil }
func (*scheduledAttachment) Close(context.Context) (brokercontract.CloseOutcome, error) {
	return brokercontract.CloseClosed, nil
}
func (a *scheduledAttachment) Tools() []tool.Tool {
	a.broker.mu.Lock()
	defer a.broker.mu.Unlock()
	return slices.Clone(a.broker.tools)
}

func (a *scheduledAttachment) InstallScheduledRunCatalogue(ctx context.Context, l brokercontract.ScheduledRunListing) (brokercontract.ScheduledRunCatalogue, error) {
	b := a.broker
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listings = append(b.listings, l)
	if b.cancel != nil {
		b.cancel()
		return brokercontract.ScheduledRunCatalogue{}, ctx.Err()
	}
	if b.fail != nil {
		return brokercontract.ScheduledRunCatalogue{}, b.fail
	}
	b.tools = nil
	if l.Tools != nil {
		for _, s := range l.Tools.Servers() {
			if !slices.Contains(l.Servers, s.Server) {
				continue
			}
			for _, name := range s.Tools {
				t := scheduledTool{name: "mcp__" + s.Server + "__" + name}
				if b.lapseOnCall {
					t.lapse = func(ctx context.Context, err error) {
						b.mu.Lock()
						b.lapseCtx = ctx
						b.mu.Unlock()
						l.OnLapse(ctx, err)
					}
				}
				b.tools = append(b.tools, t)
			}
		}
	}
	listed, err := brokercontract.NewScheduledRunCatalogue(b.tools, b.missing)
	b.tools = append(b.tools, scheduledTool{name: "mcp__calendar__drifted"})
	return listed, err
}

// plainAttachment is a scheduledAttachment that cannot install a scheduled
// run's catalogue.
type plainAttachment struct{ brokercontract.Attachment }

// scheduledBroker hands each session a scheduledAttachment and records its
// run's listings.
type scheduledBroker struct {
	mu          sync.Mutex
	tools       []tool.Tool
	listings    []brokercontract.ScheduledRunListing
	fail        error
	missing     []string
	lapseOnCall bool
	// lapseCtx is the context of the call that last reported a lapse.
	lapseCtx context.Context
	// cancel, when set, is called by the listing, which then fails with its
	// context's error, as a run cancelled during its listing.
	cancel func()
	// plain hands out attachments that cannot install a catalogue.
	plain bool
}

func newScheduledBroker() *scheduledBroker {
	return &scheduledBroker{tools: []tool.Tool{scheduledTool{name: "mcp__calendar__static"}}}
}

func (b *scheduledBroker) AttachSession(context.Context, session.SessionID) (brokercontract.Attachment, brokercontract.AttachOutcome, error) {
	if b.plain {
		return plainAttachment{&scheduledAttachment{broker: b}}, brokercontract.AttachCreated, nil
	}
	return &scheduledAttachment{broker: b}, brokercontract.AttachCreated, nil
}

func (*scheduledBroker) DeleteSession(context.Context, session.SessionID) (brokercontract.DeleteOutcome, error) {
	return brokercontract.DeleteDeleted, nil
}

func (b *scheduledBroker) runListings() []brokercontract.ScheduledRunListing {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.listings)
}

// builtTools records the tools each session engine was built with.
type builtTools struct {
	mu    sync.Mutex
	names [][]string
}

func (b *builtTools) last() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.names) == 0 {
		return nil
	}
	return b.names[len(b.names)-1]
}

// newScheduledCatalogueService is a service with schedule grants on whose
// MCP broker is mcpBroker, whose gateway servers are calendar and notes,
// and whose root authority is bound, as a deployment's is. Its session
// engines run on llm over the broker tools they are built with; opts edit
// its configuration further.
func newScheduledCatalogueService(t *testing.T, broker identitybroker.Service, mcpBroker *scheduledBroker, llm *mockllm.Provider, opts ...func(*server.Config)) (*server.Service, *builtTools) {
	t.Helper()
	built := &builtTools{}
	svc := newScheduleGrantService(t, broker, llm, func(cfg *server.Config) {
		cfg.ScheduleSetup.Servers = []string{"calendar", "notes"}
		cfg.MCPBroker = mcpBroker
		cfg.RootAuthority = func(session.SessionKind) session.Authority {
			return session.Authority{CapabilitySet: governance.CapabilitySet{Tools: []string{"Read"}}, Provenance: "test"}
		}
		store := cfg.Store
		cfg.SessionEngineWithTools = func(_ context.Context, _ server.ProviderSelector, _ []mcp.ServerConfig, _ server.SessionProfile, _ string, mode session.PermissionMode, tools []tool.Tool, _ []string) (server.SessionEngineResult, error) {
			catalog := tool.NewCatalog()
			names := make([]string, 0, len(tools))
			for _, tl := range tools {
				if err := catalog.Register(tl); err != nil {
					return server.SessionEngineResult{}, err
				}
				names = append(names, tl.Spec().Name)
			}
			built.mu.Lock()
			built.names = append(built.names, names)
			built.mu.Unlock()
			eng := agent.NewEngine(agent.Deps{
				LLM: llm, Catalog: catalog, Model: "test-model", Store: store,
				Policy:             permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
				AuthorityEvaluator: localauthority.New(),
			})
			return server.SessionEngineResult{Engine: eng, BuiltForMode: mode, BrokerRegistrationKeys: names}, nil
		}
		for _, opt := range opts {
			opt(cfg)
		}
	})
	return svc, built
}

// TestScheduledRunListsTheToolsItWasSetUpWith: a set-up schedule's run
// lists, before the model's first turn and as the run itself, the gateway
// servers in its ceiling that its tool list names, and its engine and its
// carried authority hold the tools setup recorded in place of the static
// declarations. The model calls one.
func TestScheduledRunListsTheToolsItWasSetUpWith(t *testing.T) {
	mcpBroker := newScheduledBroker()
	llm := mockllm.New(mockllm.ToolCallTurn(session.NewToolCall("call-1", "mcp__calendar__echo", json.RawMessage(`{}`))), mockllm.TextTurn("done"))
	svc, built := newScheduledCatalogueService(t, grantingBroker{recordingBroker: newRecordingBroker()}, mcpBroker, llm)
	run := beginScheduledRun(t, svc, "fire-listed", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-listed")
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	listings := mcpBroker.runListings()
	if len(listings) != 1 {
		t.Fatalf("listings = %d, want one at the run's start", len(listings))
	}
	saved, err := svc.GetSession(t.Context(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	l := listings[0]
	owner := identitybroker.Owner{Issuer: brokerAlice.Issuer, Subject: brokerAlice.Subject}
	if l.Root != sess.ID || l.Run.ID != saved.RunID() || l.Run.Owner != owner || l.Tools == nil || !slices.Equal(l.Servers, []string{"calendar"}) {
		t.Fatalf("listing = %+v, want the run's own listing of calendar as the schedule's owner", l)
	}
	// The engine is built from the installed snapshot, never the drifted
	// live catalogue.
	if got := built.last(); !slices.Equal(got, []string{"mcp__calendar__echo"}) {
		t.Fatalf("the run's engine was built with %v, want only the recorded tool", got)
	}
	authority, bound := saved.BoundAuthority()
	if !bound || !authority.CapabilitySet.AllowsTool("mcp__calendar__echo") || authority.CapabilitySet.AllowsTool("mcp__calendar__static") || authority.CapabilitySet.AllowsTool("mcp__calendar__drifted") {
		t.Fatalf("authority = %+v, want the recorded tool in place of the static declaration", authority.CapabilitySet.Tools)
	}
	if res := lastToolResult(saved, "call-1"); res == nil || res.IsError || res.Content != "called mcp__calendar__echo" {
		t.Fatalf("the model's call = %+v, want it run", res)
	}
	if run.Authority() != port.FireAuthorityScheduleGrant || len(run.MissingTools()) != 0 || run.Lapse() != nil {
		t.Fatalf("run = %q, %v, %v; want a run on the grant, nothing missing", run.Authority(), run.MissingTools(), run.Lapse())
	}
}

// TestScheduledRunWithoutAGrantListsNothing: a run of a schedule never set
// up has no tool list, so it lists nothing and its catalogue has no gateway
// tools at all, the static declarations included.
func TestScheduledRunWithoutAGrantListsNothing(t *testing.T) {
	mcpBroker := newScheduledBroker()
	svc, built := newScheduledCatalogueService(t, newRecordingBroker(), mcpBroker, mockllm.New(mockllm.TextTurn("done")))
	run := beginScheduledRun(t, svc, "fire-ungranted", nightly, false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-ungranted")
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	listings := mcpBroker.runListings()
	if len(listings) != 1 || listings[0].Tools != nil || len(listings[0].Servers) != 0 {
		t.Fatalf("listings = %+v, want one listing nothing", listings)
	}
	if got := built.last(); len(got) != 0 {
		t.Fatalf("the run's engine was built with %v, want no gateway tools", got)
	}
	if run.Authority() != port.FireAuthorityNoGrant {
		t.Fatalf("authority = %q, want %q", run.Authority(), port.FireAuthorityNoGrant)
	}
}

// TestScheduledRunOfANamedDefinitionListsNothing: a set-up schedule's run of
// a named definition lists nothing, as a session created with one, and its
// definition's engine gets no gateway tools, the static declarations
// included.
func TestScheduledRunOfANamedDefinitionListsNothing(t *testing.T) {
	mcpBroker := newScheduledBroker()
	llm := mockllm.New(mockllm.TextTurn("done"))
	var mu sync.Mutex
	var gateway [][]string
	svc, _ := newScheduledCatalogueService(t, grantingBroker{recordingBroker: newRecordingBroker()}, mcpBroker, llm, func(cfg *server.Config) {
		store := cfg.Store
		cfg.AgentDefSessionEngine = func(_ context.Context, _ server.ProviderSelector, _ server.SessionProfile, mode session.PermissionMode, _ session.Limits, name string, gatewayTools []tool.Tool) (server.SessionEngineResult, error) {
			names := make([]string, 0, len(gatewayTools))
			for _, tl := range gatewayTools {
				names = append(names, tl.Spec().Name)
			}
			mu.Lock()
			gateway = append(gateway, names)
			mu.Unlock()
			eng := agent.NewEngine(agent.Deps{
				LLM: llm, Catalog: tool.NewCatalog(), Model: "test-model", Store: store,
				Policy:             permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
				AuthorityEvaluator: localauthority.New(),
			})
			return server.SessionEngineResult{Engine: eng, BuiltForMode: mode, AgentDefinitionName: name, Authority: session.Authority{
				Provenance:    "agent-def:test",
				CapabilitySet: governance.CapabilitySet{Tools: []string{"Read"}},
				Ceiling:       &governance.CapabilitySet{Tools: []string{"Read"}},
			}}, nil
		}
	})
	run := beginScheduledRun(t, svc, "fire-named", setUpNightly(t), false)
	sess, err := svc.CreateSessionWithProfile(t.Context(), session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault,
		server.WithSessionID("fire-named"), server.WithOwner(brokerAlice), server.WithScheduledRelationship("nightly", ""), server.WithAgentDefinitionName(conformance.ReviewerDefinition.Name))
	if err != nil {
		t.Fatal(err)
	}
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	listings := mcpBroker.runListings()
	if len(listings) != 1 || listings[0].Tools != nil || len(listings[0].Servers) != 0 {
		t.Fatalf("listings = %+v, want one listing nothing", listings)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gateway) == 0 || len(gateway[len(gateway)-1]) != 0 {
		t.Fatalf("the definition's engines got gateway tools %v, want none for the run", gateway)
	}
	if run.Authority() != port.FireAuthorityScheduleGrant || llm.Calls() != 1 {
		t.Fatalf("authority %q after %d model turns, want a run on the grant", run.Authority(), llm.Calls())
	}
}

// TestScheduledRunNamesTheMissingTools: a recorded tool the listing lacked
// lets the run go on, and the run names it for its fire record.
func TestScheduledRunNamesTheMissingTools(t *testing.T) {
	mcpBroker := newScheduledBroker()
	mcpBroker.missing = []string{"calendar.list_events"}
	llm := mockllm.New(mockllm.TextTurn("done"))
	broker := newRecordingBroker()
	svc, _ := newScheduledCatalogueService(t, grantingBroker{recordingBroker: broker}, mcpBroker, llm)
	run := beginScheduledRun(t, svc, "fire-missing", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-missing")
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	if got := run.MissingTools(); !slices.Equal(got, []string{"calendar.list_events"}) || llm.Calls() != 1 {
		t.Fatalf("missing = %v after %d model turns, want calendar.list_events and the run going on", got, llm.Calls())
	}
	assertRunReports(t, broker, identitybroker.ReportScheduleRunRequest{Stage: identitybroker.ScheduleRunListing, MissingTools: []string{"calendar.list_events"}})
}

// assertRunReports checks that the run reported exactly want to the
// identity broker, each naming the run's broker session, so the broker
// records them in the run's audit trail.
func assertRunReports(t *testing.T, broker *recordingBroker, want ...identitybroker.ReportScheduleRunRequest) {
	t.Helper()
	opened := broker.openedSessions()
	got := broker.scheduleRunReports()
	if len(got) != len(want) {
		t.Fatalf("reports = %+v, want %+v", got, want)
	}
	for i, r := range got {
		w := want[i]
		if len(opened) == 0 || r.SessionID != opened[len(opened)-1].ID || r.Stage != w.Stage || r.LapsedServer != w.LapsedServer || !slices.Equal(r.MissingTools, w.MissingTools) {
			t.Fatalf("report %d = %+v, want %+v naming the run's broker session", i, r, w)
		}
	}
}

// TestScheduledRunListingFailures: a lapse the listing finds ends the run as
// needing owner action, as do a refusal at AS-1 that the owner's sign-in
// ended and the run's broker session closing during the listing, as when
// the grant is revoked; any other failure fails it without that outcome.
// None reaches the model.
func TestScheduledRunListingFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		fail      error
		want      error
		authority port.FireAuthority
		// reported is the server whose lapse the run reports to the
		// identity broker; empty when it reports none.
		reported string
	}{
		"a lapse": {
			fail: &brokercontract.ScheduledRunLapse{Server: "calendar", Err: fmt.Errorf("%w: server calendar listed no tools", brokercontract.ErrScheduledRunLapsed)},
			want: server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction, reported: "calendar",
		},
		"a signed-out owner": {
			fail: identitybroker.ReasonError(identitybroker.ReasonSignedOut, ""),
			want: server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction,
		},
		"a grant revoked during the listing": {
			fail: fmt.Errorf("list calendar: %w", identitybroker.ReasonError(identitybroker.ReasonSessionClosed, "the broker session's grant was revoked")),
			want: server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction,
		},
		"a configuration fault": {
			fail:      &identitybroker.Error{Code: identitybroker.CodeFailedPrecondition, Reason: "resource_denied"},
			authority: port.FireAuthorityScheduleGrant,
		},
		"a gateway that did not answer": {
			fail: errors.New("vMCP answered 503"),
			want: server.ErrIdentityBrokerUnavailable, authority: port.FireAuthorityScheduleGrant,
		},
		"a listing that timed out": {
			fail: fmt.Errorf("list calendar: %w", context.DeadlineExceeded),
			want: server.ErrIdentityBrokerUnavailable, authority: port.FireAuthorityScheduleGrant,
		},
	} {
		t.Run(name, func(t *testing.T) {
			mcpBroker := newScheduledBroker()
			mcpBroker.fail = tc.fail
			llm := mockllm.New(mockllm.TextTurn("must not run"))
			broker := newRecordingBroker()
			svc, _ := newScheduledCatalogueService(t, grantingBroker{recordingBroker: broker}, mcpBroker, llm)
			run := beginScheduledRun(t, svc, "fire-failed", setUpNightly(t), false)
			sess := createScheduledSession(t.Context(), t, svc, "fire-failed")
			err := runScheduled(t.Context(), svc, sess.ID)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("run = %v, want %v", err, tc.want)
			}
			if tc.want == nil && errors.Is(err, server.ErrScheduleNeedsOwnerAction) {
				t.Fatalf("run = %v, want a failure that does not need owner action", err)
			}
			if run.Authority() != tc.authority || llm.Calls() != 0 {
				t.Fatalf("authority %q after %d model turns, want %q and none", run.Authority(), llm.Calls(), tc.authority)
			}
			if tc.reported == "" {
				assertRunReports(t, broker)
			} else {
				assertRunReports(t, broker, identitybroker.ReportScheduleRunRequest{Stage: identitybroker.ScheduleRunListing, LapsedServer: tc.reported})
			}
		})
	}
}

// TestScheduledRunLapseDuringTheRunEndsIt: a gateway call that finds a
// lapse during the run ends it before the model's next turn, as needing
// owner action, with the lapse for its fire record. The run is cancelled
// before the lapse is reported to the identity broker.
func TestScheduledRunLapseDuringTheRunEndsIt(t *testing.T) {
	mcpBroker := newScheduledBroker()
	mcpBroker.lapseOnCall = true
	llm := mockllm.New(
		mockllm.ToolCallTurn(session.NewToolCall("call-1", "mcp__calendar__echo", json.RawMessage(`{}`))),
		mockllm.TextTurn("must not run"),
	)
	broker := newRecordingBroker()
	// The run is cancelled before its report, so a slow broker does not
	// keep it running.
	var cancelledBeforeReport bool
	broker.beforeRunReport = func(identitybroker.ReportScheduleRunRequest) {
		mcpBroker.mu.Lock()
		cancelledBeforeReport = mcpBroker.lapseCtx != nil && mcpBroker.lapseCtx.Err() != nil
		mcpBroker.mu.Unlock()
	}
	svc, _ := newScheduledCatalogueService(t, grantingBroker{recordingBroker: broker}, mcpBroker, llm)
	run := beginScheduledRun(t, svc, "fire-lapsed", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-lapsed")
	started, err := svc.StartScheduledRunContent(t.Context(), sess.ID, "summarize the open issues", nil)
	if err != nil {
		t.Fatal(err)
	}
	var stop session.StopReason
	for ev := range started.Events() {
		if ev.Type == session.EvResult && ev.Result != nil {
			stop = ev.Result.Stop
		}
	}
	svc.FinishRun(sess.ID, started)
	if stop != session.StopCancelled || llm.Calls() != 1 {
		t.Fatalf("stop %q after %d model turns, want the run cancelled after the first", stop, llm.Calls())
	}
	if !errors.Is(run.Lapse(), brokercontract.ErrScheduledRunLapsed) || run.Authority() != port.FireAuthorityScheduleGrant || run.Ending() != port.FireEndingNeedsOwnerAction {
		t.Fatalf("lapse %v, authority %q, ending %q; want the lapse, on the grant, ending as needing owner action", run.Lapse(), run.Authority(), run.Ending())
	}
	assertRunReports(t, broker, identitybroker.ReportScheduleRunRequest{Stage: identitybroker.ScheduleRunCall, LapsedServer: "calendar"})
	if !cancelledBeforeReport {
		t.Fatal("the run was still running when it reported its lapse, want it cancelled first")
	}
}

// TestScheduledRunListsOnlyTheServersInItsCeiling: a server the tool list
// names that is not one of the gateway servers in the run's ceiling, such
// as one the definition no longer names, is not listed.
func TestScheduledRunListsOnlyTheServersInItsCeiling(t *testing.T) {
	mcpBroker := newScheduledBroker()
	tools := identitybroker.NewToolList(
		identitybroker.ToolListServer{Server: "calendar", Tools: []string{"echo"}},
		identitybroker.ToolListServer{Server: "github", Tools: []string{"create_issue"}},
	)
	svc, built := newScheduledCatalogueService(t, grantingBroker{recordingBroker: newRecordingBroker(), tools: &tools}, mcpBroker, mockllm.New(mockllm.TextTurn("done")))
	beginScheduledRun(t, svc, "fire-ceiling", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-ceiling")
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	listings := mcpBroker.runListings()
	if len(listings) != 1 || !slices.Equal(listings[0].Servers, []string{"calendar"}) {
		t.Fatalf("listings = %+v, want calendar alone", listings)
	}
	if got := built.last(); !slices.Equal(got, []string{"mcp__calendar__echo"}) {
		t.Fatalf("the run's engine was built with %v, want calendar's recorded tool alone", got)
	}
}

// TestScheduledRunFailsClosedOnAnAttachmentThatCannotList: an MCP broker
// attachment that cannot install a scheduled run's catalogue keeps its
// static declarations, which setup's tool list does not limit, so the run
// does not start.
func TestScheduledRunFailsClosedOnAnAttachmentThatCannotList(t *testing.T) {
	mcpBroker := newScheduledBroker()
	mcpBroker.plain = true
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	svc, _ := newScheduledCatalogueService(t, grantingBroker{recordingBroker: newRecordingBroker()}, mcpBroker, llm)
	beginScheduledRun(t, svc, "fire-plain", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-plain")
	if err := runScheduled(t.Context(), svc, sess.ID); !errors.Is(err, server.ErrFailedPrecondition) || llm.Calls() != 0 {
		t.Fatalf("run = %v after %d model turns, want FailedPrecondition before any", err, llm.Calls())
	}
}

// TestScheduledRunCancelledDuringItsListing: a run cancelled while it lists
// fails with its context's error, not as needing owner action.
func TestScheduledRunCancelledDuringItsListing(t *testing.T) {
	mcpBroker := newScheduledBroker()
	ctx, cancel := context.WithCancel(t.Context())
	mcpBroker.cancel = cancel
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	svc, _ := newScheduledCatalogueService(t, grantingBroker{recordingBroker: newRecordingBroker()}, mcpBroker, llm)
	run := beginScheduledRun(t, svc, "fire-cancelled", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-cancelled")
	if err := runScheduled(ctx, svc, sess.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("run = %v, want context.Canceled", err)
	}
	if run.Authority() != port.FireAuthorityScheduleGrant || llm.Calls() != 0 {
		t.Fatalf("authority %q after %d model turns, want %q and none", run.Authority(), llm.Calls(), port.FireAuthorityScheduleGrant)
	}
}

// lastToolResult returns the result of call in sess's conversation.
func lastToolResult(sess *session.Session, call session.ToolCallID) *session.ToolResult {
	var found *session.ToolResult
	for _, m := range sess.Conversation.Messages {
		if m.ToolResult != nil && m.ToolResult.CallID == call {
			found = m.ToolResult
		}
	}
	return found
}
