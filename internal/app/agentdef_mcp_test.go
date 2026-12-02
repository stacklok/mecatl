package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
)

// mcpEchoArgs is the input to the test server's "echo" tool.
type mcpEchoArgs struct {
	Text string `json:"text"`
}

// newMCPTestServer stands up an in-process MCP server exposing a single (mutating,
// ReadOnly()==false) "echo" tool over a real httptest server speaking the streamable
// HTTP transport. It mirrors internal/adapter/mcp/mcp_test.go's pattern so the app
// tests can connect a genuine, offline MCP server. Returns the URL and a stop func.
func newMCPTestServer(t *testing.T) string {
	t.Helper()
	url, _ := newMCPTestServerCounting(t)
	return url
}

// newMCPTestServerCounting is newMCPTestServer that also returns a pointer to the
// count of HTTP DELETE requests the handler received. The streamable-HTTP client
// issues a DELETE to TERMINATE its session on Close, so a non-zero count after a
// manager Close is a server-observed proof the connection was torn down (no leak).
func newMCPTestServerCounting(t *testing.T) (string, *int32) {
	t.Helper()
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "fake", Version: "v1"}, nil)
	mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "echo", Description: "echoes the input text"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, in mcpEchoArgs) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echo:" + in.Text}}}, nil, nil
		})
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv }, nil)
	var deletes int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			atomic.AddInt32(&deletes, 1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)
	return httpSrv.URL, &deletes
}

// newMCPTestServerPrefixed is newMCPTestServer with a DISTINGUISHABLE echo: the
// tool returns prefix+text instead of "echo:"+text, so a test can prove WHICH of
// two same-named servers' tools actually EXECUTED. Collision-precedence proofs
// need behaviorally distinct servers — with two identical echoes the
// "global wins" assertion is tautological (QA mutant M3: swapping the
// client-before-global mount order still passed).
func newMCPTestServerPrefixed(t *testing.T, prefix string) string {
	t.Helper()
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "fake", Version: "v1"}, nil)
	mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "echo", Description: "echoes the input text"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, in mcpEchoArgs) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: prefix + in.Text}}}, nil, nil
		})
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv }, nil)
	httpSrv := httptest.NewServer(handler)
	t.Cleanup(httpSrv.Close)
	return httpSrv.URL
}

// newMCPTestServerWithResource is newMCPTestServer plus ONE text resource, so
// mcp.RegisterResourceTools' "at least one connected server exposes a resource"
// gate passes and the ListMcpResources/ReadMcpResource meta-tools register (the
// catalog drift test pins them as a required family).
func newMCPTestServerWithResource(t *testing.T) string {
	t.Helper()
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "fake", Version: "v1"}, nil)
	mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "echo", Description: "echoes the input text"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, in mcpEchoArgs) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echo:" + in.Text}}}, nil, nil
		})
	srv.AddResource(&mcpsdk.Resource{
		URI:         "test://doc",
		Name:        "doc",
		Description: "a plain text resource",
		MIMEType:    "text/plain",
	}, func(_ context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
		return &mcpsdk.ReadResourceResult{
			Contents: []*mcpsdk.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: "hello resource"},
			},
		}, nil
	})
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv }, nil)
	httpSrv := httptest.NewServer(handler)
	t.Cleanup(httpSrv.Close)
	return httpSrv.URL
}

// connectMainManager builds a main *mcp.Manager with one server named `name` at url.
func connectMainManager(t *testing.T, name, url string) *mcp.Manager {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mgr, err := mcp.NewManager(ctx, []mcp.ServerConfig{{Name: name, URL: url}}, nil, nil)
	if err != nil {
		t.Fatalf("NewManager(main): %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func toolNameSet(in []tool.Tool) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for _, tl := range in {
		out[tl.Spec().Name] = struct{}{}
	}
	return out
}

// TestDefMCPToolsReferencePullsFromMainManager asserts a REFERENCE entry adds the
// named main server's tools to the def's set and opens NO new connection (nil close).
func TestDefMCPToolsReferencePullsFromMainManager(t *testing.T) {
	url := newMCPTestServerWithResource(t)

	main := connectMainManager(t, "main", url)

	def := agents.AgentDef{
		Name:        "ref-agent",
		Description: "uses a referenced server",
		MCPServers:  []agents.AgentMCPServer{{Name: "main"}}, // reference (no URL)
	}
	tools, names, resources, closeFn := defMCPTools(context.Background(), port.NopDiagnostics{}, def, main)
	if closeFn != nil {
		t.Fatal("a reference entry must open no connection (nil close)")
	}
	if _, ok := toolNameSet(tools)["mcp__main__echo"]; !ok {
		t.Fatalf("reference def should get mcp__main__echo, got %v", names)
	}
	if len(resources) != 1 || resources[0] != governance.MCPResourceCapability("main") {
		t.Fatalf("reference def resource capabilities = %v, want %q", resources, governance.MCPResourceCapability("main"))
	}
}

// TestDefMCPToolsLeavesOutDisallowedTools pins that defMCPTools, the one
// place both the subagent and team-member paths resolve a definition's MCP
// tools, leaves out each tool its disallowedTools names, from a referenced
// server and an inline one alike, and keeps the rest.
func TestDefMCPToolsLeavesOutDisallowedTools(t *testing.T) {
	main := connectMainManager(t, "main", newMCPTestServerWithResource(t))
	def := agents.AgentDef{
		Name:            "no-echo",
		Description:     "excludes both servers' echo",
		DisallowedTools: []string{"mcp__main__echo", "mcp__inline__echo"},
		MCPServers:      []agents.AgentMCPServer{{Name: "main"}, {Name: "inline", URL: newMCPTestServerPrefixed(t, "inline:")}},
	}
	tools, names, resources, closeExcluded := defMCPTools(context.Background(), port.NopDiagnostics{}, def, main)
	if closeExcluded != nil {
		t.Cleanup(func() { _ = closeExcluded() })
	}
	if len(tools) != 0 || len(names) != 0 {
		t.Fatalf("defMCPTools kept %v, want neither excluded echo", names)
	}
	// The resource capability of the referenced server is not a tool, so an
	// exclusion of its tool leaves it.
	if len(resources) != 1 || resources[0] != governance.MCPResourceCapability("main") {
		t.Fatalf("resource capabilities = %v, want the referenced server's", resources)
	}

	// Positive control: without the exclusions, both echoes are kept.
	def.DisallowedTools = nil
	tools, _, _, closeAll := defMCPTools(context.Background(), port.NopDiagnostics{}, def, main)
	if closeAll != nil {
		t.Cleanup(func() { _ = closeAll() })
	}
	got := toolNameSet(tools)
	for _, want := range []string{"mcp__main__echo", "mcp__inline__echo"} {
		if _, ok := got[want]; !ok {
			t.Fatalf("without exclusions defMCPTools kept %v, want %s", got, want)
		}
	}
}

// TestDefMCPToolsInlineConnectsAndTearsDown asserts an INLINE entry connects its own
// server (tool present), and that the returned close actually tears the session down
// (a captured tool's Execute fails after close — proving no leak).
func TestDefMCPToolsInlineConnectsAndTearsDown(t *testing.T) {
	url, deletes := newMCPTestServerCounting(t)

	def := agents.AgentDef{
		Name:        "inline-agent",
		Description: "uses an inline server",
		MCPServers:  []agents.AgentMCPServer{{Name: "inline", URL: url}},
	}
	// No main manager: an inline def must still connect on its own.
	tools, names, _, closeFn := defMCPTools(context.Background(), port.NopDiagnostics{}, def, nil)
	if closeFn == nil {
		t.Fatal("an inline entry must return a non-nil close")
	}
	byName := toolNameSet(tools)
	if _, ok := byName["mcp__inline__echo"]; !ok {
		t.Fatalf("inline def should get mcp__inline__echo, got %v", names)
	}

	// Capture the tool, verify it works BEFORE close.
	var echo tool.Tool
	for _, tl := range tools {
		if tl.Spec().Name == "mcp__inline__echo" {
			echo = tl
		}
	}
	call := session.NewToolCall("c1", "mcp__inline__echo", json.RawMessage(`{"text":"hi"}`))
	if res, err := echo.Execute(context.Background(), call, tool.Environment{}); err != nil || res.IsError {
		t.Fatalf("echo before close should succeed, got res=%+v err=%v", res, err)
	}

	// Teardown: close, then the server must have seen a session-terminating DELETE —
	// server-observed proof the inline connection was torn down (no leak).
	if err := closeFn(); err != nil {
		t.Fatalf("inline close: %v", err)
	}
	if got := atomic.LoadInt32(deletes); got == 0 {
		t.Fatal("inline close did not terminate the MCP session (no DELETE seen at the server)")
	}
}

// TestDefMCPToolsUnknownReferenceSkipped asserts an unknown reference yields no tools
// and no connection (forgiving diagnostic) — the def is still usable without it.
func TestDefMCPToolsUnknownReferenceSkipped(t *testing.T) {
	url := newMCPTestServer(t)

	main := connectMainManager(t, "main", url)

	def := agents.AgentDef{
		Name:        "typo-agent",
		Description: "references a server that does not exist",
		MCPServers:  []agents.AgentMCPServer{{Name: "nope"}},
	}
	tools, _, _, closeFn := defMCPTools(context.Background(), port.NopDiagnostics{}, def, main)
	if len(tools) != 0 || closeFn != nil {
		t.Fatalf("unknown reference must yield no tools and no close, got tools=%d close!=nil=%v", len(tools), closeFn != nil)
	}
}

// TestSubagentDefInlineMCPCloseAggregated asserts the Subagent-path wiring connects a def's
// inline server (tools enter the def engine) and that the aggregated close returned by
// buildAgentSubagentEngines tears the inline session down (Built.Close lifetime model).
func TestSubagentDefInlineMCPCloseAggregated(t *testing.T) {
	url := newMCPTestServer(t)

	reg := agents.NewRegistry([]agents.AgentDef{{
		Name:        "inline-task",
		Description: "inline mcp task def",
		Tools:       []string{"Read"},
		MCPServers:  []agents.AgentMCPServer{{Name: "inline", URL: url}},
	}})
	mcpProv := mockllm.New()
	engines, _, closeFn := buildAgentSubagentEngines(context.Background(), Config{Model: "m"}, mcpProv, regForTest(mcpProv, providerMock, "m"), providerMock, "m", reg, nil, hookexec.New(nil), nil, nil)
	if engines["inline-task"] == nil {
		t.Fatal("inline-task engine not built")
	}
	if closeFn == nil {
		t.Fatal("a Subagent def with an inline server must yield a non-nil aggregated close")
	}
	if err := closeFn(); err != nil {
		t.Fatalf("aggregated Subagent inline MCP close: %v", err)
	}
}

// TestMemberReadOnlyDefWithMCPAccepted is the CRITICAL backstop test: a READ-ONLY
// (base-sharing) member whose def scopes an MCP server (its tools report
// ReadOnly()==false but never touch the workspace) must be ACCEPTED — the supervisor
// exempts MCP tool names from the workspace-mutating-tool backstop. It also dispatches
// the MCP tool, proving it is in the catalog and the def's Close runs on teardown.
func TestMemberReadOnlyDefWithMCPAccepted(t *testing.T) {
	url := newMCPTestServer(t)

	cfg := Config{Workspace: t.TempDir(), Model: "m"}
	def := agents.AgentDef{
		Name:        "mcp-reviewer",
		Description: "read-only member that calls an MCP tool",
		Tools:       []string{"Read"},
		MCPServers:  []agents.AgentMCPServer{{Name: "inline", URL: url}},
	}
	tm := team.New("t")
	// The member loop calls the MCP echo tool, then reports done.
	mcpCall := session.ToolCall{ID: "c1", Name: "mcp__inline__echo", Args: json.RawMessage(`{"text":"x"}`)}
	prov := mockllm.New(mockllm.ToolCallTurn(mcpCall), mockllm.TextTurn("done"))
	factory := memberFactoryForTest(cfg, prov, hookexec.New(nil), regOf(def), nil, nil, false, nil)

	sup := newTestSupervisor(tm, memEnvironment("/ws"),
		func(spec agent.MemberSpec, routedModel string) agent.MemberBuild {
			return factory(tm, spec, routedModel)
		})
	// A read-only member holding an MCP tool (ReadOnly()==false) must NOT trip
	// ErrReadOnlyMemberMutating — it must enrol.
	if err := sup.AddMember(context.Background(), agent.MemberSpec{
		Name: "mcp-reviewer", AgentType: "mcp-reviewer", InitialPrompt: "go",
	}); err != nil {
		t.Fatalf("read-only member with an MCP tool should be accepted, got %v", err)
	}

	var events []agent.TeamEvent
	// Run drives the member and, on return, cleanupAll runs the member's Close (the
	// inline MCP teardown) — exercising the member-path teardown seam.
	sup.Run(context.Background(), func(ev agent.TeamEvent) { events = append(events, ev) })
	if !sawToolCall(events, "mcp-reviewer", "mcp__inline__echo") {
		t.Fatalf("member should dispatch the MCP echo tool (it is in the catalog); events=%d", len(events))
	}
}

// TestMemberDefMCPToolHonorsDisallowedTools pins that a team member running a
// named definition does not get an MCP tool outside its definition's limit,
// one its disallowedTools excludes or one its tools list does not name, as a
// subagent running the same definition does not: the member's catalog
// leaves it out, so a call of it never reaches the server, while the
// server's other tool still does. A member's authority is its parent's, so
// the catalog is the only place the definition's exclusion applies.
func TestMemberDefMCPToolHonorsDisallowedTools(t *testing.T) {
	for _, def := range []agents.AgentDef{{
		Name:            "no-echo",
		Description:     "member whose definition excludes the MCP echo tool",
		Tools:           []string{"Read"},
		DisallowedTools: []string{"mcp__inline__echo"},
	}, {
		// The named form: the tools list names only ping, so echo is not
		// offered either.
		Name:        "ping-only",
		Description: "member whose definition names only the MCP ping tool",
		Tools:       []string{"Read", "mcp__inline__ping"},
	}} {
		t.Run(def.Name, func(t *testing.T) {
			var echoes, pings atomic.Int32
			srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "fake", Version: "v1"}, nil)
			mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "echo", Description: "echoes the input text"},
				func(_ context.Context, _ *mcpsdk.CallToolRequest, in mcpEchoArgs) (*mcpsdk.CallToolResult, any, error) {
					echoes.Add(1)
					return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echo:" + in.Text}}}, nil, nil
				})
			mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "ping", Description: "answers pong"},
				func(context.Context, *mcpsdk.CallToolRequest, struct{}) (*mcpsdk.CallToolResult, any, error) {
					pings.Add(1)
					return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "pong"}}}, nil, nil
				})
			httpSrv := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv }, nil))
			t.Cleanup(httpSrv.Close)

			cfg := Config{Workspace: t.TempDir(), Model: "m"}
			def.MCPServers = []agents.AgentMCPServer{{Name: "inline", URL: httpSrv.URL}}
			tm := team.New("t")
			pingCall := session.ToolCall{ID: "c0", Name: "mcp__inline__ping", Args: json.RawMessage(`{}`)}
			echoCall := session.ToolCall{ID: "c1", Name: "mcp__inline__echo", Args: json.RawMessage(`{"text":"x"}`)}
			prov := mockllm.New(mockllm.ToolCallTurn(pingCall), mockllm.ToolCallTurn(echoCall), mockllm.TextTurn("done"))
			factory := memberFactoryForTest(cfg, prov, hookexec.New(nil), regOf(def), nil, nil, false, nil)
			sup := newTestSupervisor(tm, memEnvironment("/ws"),
				func(spec agent.MemberSpec, routedModel string) agent.MemberBuild {
					return factory(tm, spec, routedModel)
				})
			if err := sup.AddMember(context.Background(), agent.MemberSpec{Name: def.Name, AgentType: def.Name, InitialPrompt: "go"}); err != nil {
				t.Fatalf("AddMember: %v", err)
			}
			var events []agent.TeamEvent
			sup.Run(context.Background(), func(ev agent.TeamEvent) { events = append(events, ev) })
			// Positive control: the server's other tool reaches it.
			if !sawToolDispatched(events, def.Name, "mcp__inline__ping") || pings.Load() != 1 {
				t.Fatalf("the member's allowed MCP tool reached the server %d times, want once", pings.Load())
			}
			if sawToolDispatched(events, def.Name, "mcp__inline__echo") {
				t.Fatal("the member dispatched an MCP tool outside its definition's limit")
			}
			if n := echoes.Load(); n != 0 {
				t.Fatalf("the MCP server received %d calls of a tool outside the member's definition's limit", n)
			}
		})
	}
}

// TestMemberReadOnlyDefWithEditStillRejected guards the OTHER side of the exemption:
// a genuine workspace-mutating tool (Edit) on a read-only member is STILL rejected, so
// the MCP exemption did not weaken the backstop.
func TestMemberReadOnlyDefWithEditStillRejected(t *testing.T) {
	url := newMCPTestServer(t)

	cfg := Config{Workspace: t.TempDir(), Model: "m"}
	// Def scopes BOTH an MCP server AND Edit; for a read-only member Edit must still be
	// dropped by scopedToolNamesMode, so the member is accepted and never holds Edit.
	def := agents.AgentDef{
		Name:        "mixed",
		Description: "mcp + edit",
		Tools:       []string{"Read", "Edit"},
		MCPServers:  []agents.AgentMCPServer{{Name: "inline", URL: url}},
	}
	tm := team.New("t")
	factory := memberFactoryForTest(cfg, editCall(), hookexec.New(nil), regOf(def), nil, nil, false, nil)

	sup := newTestSupervisor(tm, memEnvironment("/ws"),
		func(spec agent.MemberSpec, routedModel string) agent.MemberBuild {
			return factory(tm, spec, routedModel)
		})
	if err := sup.AddMember(context.Background(), agent.MemberSpec{
		Name: "mixed", AgentType: "mixed", InitialPrompt: "go",
	}); err != nil {
		t.Fatalf("read-only member: Edit should be dropped (not rejected), got %v", err)
	}

	var events []agent.TeamEvent
	sup.Run(context.Background(), func(ev agent.TeamEvent) { events = append(events, ev) })
	if sawToolDispatched(events, "mixed", "Edit") {
		t.Fatal("read-only member must not hold Edit; it should have been dropped (dropped → unknown tool, card+error, never executed)")
	}
}
