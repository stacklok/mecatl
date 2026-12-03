package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/definitionloader"
)

// fakeGatewayTool is a session gateway tool of server, named as the harness
// names it.
type fakeGatewayTool struct{ server, name string }

func (f fakeGatewayTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: "mcp__" + f.server + "__" + f.name}
}
func (fakeGatewayTool) ReadOnly() bool { return true }
func (fakeGatewayTool) Execute(context.Context, session.ToolCall, tool.Environment) (session.ToolResult, error) {
	return session.ToolResult{}, nil
}
func (f fakeGatewayTool) GatewayServer() string { return f.server }

// TestDefGatewayToolsAgreesWithTheBrokersCeiling is the design's cross-check
// between the harness and the broker. Both read the same definition files
// (the harness through agentfs, the broker through its loader, both on
// agentdef) and apply their own rule: the harness picks a helper's gateway
// tools (defGatewayTools), the broker resolves a ceiling (resolveCeiling)
// and checks calls against it (Ceiling.Allows). For each definition, the
// tools the harness gives are exactly the tools the broker allows, so a
// change to either side's resolution, such as which servers or names it
// passes to the shared rule (identitybroker.DefinitionTools), fails here.
// The definitions cover both forms: a server granted whole minus exclusions,
// and one limited to the tools a definition's tools list names.
//
// The same rule gives the main agent of a session bound to a named
// definition its gateway tools (#2938), and the broker checks that root's
// calls against its definition's ceiling, so the first comparison covers it.
//
// It also covers the parent: a helper's gateway tools come from its root's,
// which today is always the built-in main agent (named helpers start no
// helpers, and helpers under a session bound to a named definition get no
// gateway tools), so its effective ceiling is its definition's intersected
// with system/main's.
// And it covers the built-in helpers, whose catalogs hold every gateway tool.
func TestDefGatewayToolsAgreesWithTheBrokersCeiling(t *testing.T) {
	definitions := map[string]string{
		"one-server":     "mcpServers: [calendar]\n",
		"two-excluded":   "mcpServers: [calendar, github]\ndisallowedTools: [mcp__calendar__echo, mcp__github__merge, Write]\n",
		"inline":         "mcpServers:\n  - name: calendar\n    url: https://inline.example.com/mcp\n",
		"unrouted":       "mcpServers: [jira]\n",
		"tools-only":     "tools: [mcp__calendar__echo]\n",
		"no-servers":     "",
		"other-excluded": "mcpServers: [calendar]\ndisallowedTools: [mcp__github__read]\n",
		"exact-names":    "mcpServers: [calendar, github]\ndisallowedTools: [mcp__github__pr.merge, mcp__GitHub__read, mcp__calendar__Echo, \"mcp__calendar__ lookup\"]\n",
		"ambiguous":      "mcpServers: [git]\ndisallowedTools: [mcp__git___x]\n",
		// The named form: tools names MCP tools, so it lists the only ones
		// the definition may call.
		"named":            "mcpServers: [calendar, github]\ntools: [Read, mcp__github__read]\n",
		"named-excluded":   "mcpServers: [github]\ntools: [mcp__github__read, mcp__github__merge]\ndisallowedTools: [mcp__github__merge]\n",
		"named-all-gone":   "mcpServers: [github, calendar]\ntools: [mcp__github__merge]\ndisallowedTools: [mcp__github__merge]\n",
		"named-absent":     "mcpServers: [github]\ntools: [mcp__github__renamed_read]\n",
		"named-exact-case": "mcpServers: [calendar, github]\ntools: [mcp__calendar__echo]\ndisallowedTools: [mcp__github__merge]\n",
		"named-ambiguous":  "mcpServers: [git]\ntools: [mcp__git___x]\n",
		"builtins-only":    "mcpServers: [github]\ntools: [Read, Grep]\n",
	}
	dir := t.TempDir()
	for name, frontmatter := range definitions {
		content := "---\nname: " + name + "\ndescription: A " + name + " specialist.\n" + frontmatter + "---\nYou help.\n"
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	servers := []string{"calendar", "github", "git"}
	sessionTools := []tool.Tool{
		fakeGatewayTool{"calendar", "echo"}, fakeGatewayTool{"calendar", "lookup"}, fakeGatewayTool{"calendar", "Echo"},
		fakeGatewayTool{"github", "merge"}, fakeGatewayTool{"github", "read"}, fakeGatewayTool{"github", "pr.merge"},
		fakeGatewayTool{"git", "_x"}, fakeGatewayTool{"git", "y"},
	}
	// allowed returns the names of the session tools every ceiling allows.
	allowed := func(ceilings ...identitybroker.Ceiling) []string {
		var out []string
		for _, st := range sessionTools {
			ft := st.(fakeGatewayTool)
			ok := true
			for _, c := range ceilings {
				ok = ok && c.Allows(ft.server, ft.name)
			}
			if ok {
				out = append(out, ft.Spec().Name)
			}
		}
		slices.Sort(out)
		return out
	}
	names := func(tools []tool.Tool) []string {
		var out []string
		for _, gt := range tools {
			out = append(out, gt.Spec().Name)
		}
		slices.Sort(out)
		return out
	}

	records, _, err := definitionloader.Load(t.Context(), definitionloader.Config{Dirs: []string{dir}, Servers: servers})
	if err != nil {
		t.Fatal(err)
	}
	ceilings := map[string]identitybroker.Ceiling{}
	builtins := map[string]identitybroker.Ceiling{}
	for _, r := range records {
		switch r.Ref.Source {
		case identitybroker.SourceGlobal:
			ceilings[r.Ref.Name] = r.Ceiling
		case identitybroker.SourceSystem:
			builtins[r.Ref.Name] = r.Ceiling
		}
	}
	discovered, skipped, err := agents.DirSource{Dir: dir}.Agents(t.Context())
	if err != nil || len(skipped) != 0 {
		t.Fatalf("harness discovery: %v, skipped %v", err, skipped)
	}
	if len(discovered) != len(definitions) || len(ceilings) != len(definitions) {
		t.Fatalf("the harness found %d definitions and the broker %d, want %d each", len(discovered), len(ceilings), len(definitions))
	}
	main, ok := builtins[identitybroker.BuiltinMain]
	if !ok {
		t.Fatal("the broker loaded no system/main")
	}
	// Both sides share the rule, so pin what it gives for the named forms
	// too: agreement alone would not catch a change to the shared rule.
	pinned := map[string][]string{
		// Once tools names an MCP tool, a referenced server none of whose
		// tools it names gets none.
		"named":          {"mcp__github__read"},
		"named-excluded": {"mcp__github__read"},
		"named-all-gone": nil,
		"named-absent":   nil,
		// Names match exactly: Echo is another tool than echo.
		"named-exact-case": {"mcp__calendar__echo"},
		"named-ambiguous":  {"mcp__git___x"},
		"builtins-only":    {"mcp__github__merge", "mcp__github__pr.merge", "mcp__github__read"},
	}
	for _, d := range discovered {
		harness := names(defGatewayTools(t.Context(), port.NopDiagnostics{}, d.Def, sessionTools))
		if want, ok := pinned[d.Def.Name]; ok && !slices.Equal(harness, want) {
			t.Errorf("%s: the harness gives %v, want %v", d.Def.Name, harness, want)
		}
		if broker := allowed(ceilings[d.Def.Name]); !slices.Equal(harness, broker) {
			t.Errorf("%s: the harness gives %v, the broker allows %v", d.Def.Name, harness, broker)
		}
		if effective := allowed(ceilings[d.Def.Name], main); !slices.Equal(harness, effective) {
			t.Errorf("%s under the main agent: the harness gives %v, the broker's effective ceiling allows %v", d.Def.Name, harness, effective)
		}
	}

	all := names(sessionTools)
	catalogs := map[string]*tool.Catalog{
		"read-only explorer": readOnlyExplorerCatalog(nil, sessionTools),
		"writable explorer":  writableExplorerCatalog(nil, "test catalog", sessionTools),
	}
	for name, ceiling := range builtins {
		if got := allowed(ceiling); !slices.Equal(got, all) {
			t.Errorf("%s: the broker allows %v, want every gateway tool %v", name, got, all)
		}
	}
	for name, cat := range catalogs {
		for _, tn := range all {
			if _, ok := cat.Lookup(tn); !ok {
				t.Errorf("%s lacks gateway tool %s, which the built-in ceiling allows", name, tn)
			}
		}
	}
}

// countingGatewayTool is a fakeGatewayTool that counts its executions.
type countingGatewayTool struct {
	fakeGatewayTool
	calls *atomic.Int32
}

func (c countingGatewayTool) Execute(_ context.Context, call session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	c.calls.Add(1)
	return session.ToolResult{CallID: call.ID, Content: "ok"}, nil
}

// TestNamedMemberGetsItsDefinitionsGatewayTools drives a real team member
// running a named definition through the member factory with the session's
// gateway tools (#2842): it gets the tools of the server its definition
// references, minus the one it excludes or limited to the one its tools list
// names, and the other tool never runs. This is the member path with a
// filesystem, which the broker allows only with Kubernetes execution, so its
// end-to-end tests reach only the file-less one.
func TestNamedMemberGetsItsDefinitionsGatewayTools(t *testing.T) {
	for _, def := range []agents.AgentDef{{
		Name:            "no-echo",
		Description:     "member whose definition excludes the gateway's echo tool",
		Tools:           []string{"Read"},
		DisallowedTools: []string{"mcp__calendar__echo"},
		MCPServers:      []agents.AgentMCPServer{{Name: "calendar"}},
	}, {
		Name:        "lookup-only",
		Description: "member whose definition names only the gateway's lookup tool",
		Tools:       []string{"Read", "mcp__calendar__lookup"},
		MCPServers:  []agents.AgentMCPServer{{Name: "calendar"}},
	}} {
		t.Run(def.Name, func(t *testing.T) {
			var lookups, echoes atomic.Int32
			cfg := Config{Workspace: t.TempDir(), Model: "m"}
			cfg.helperTools = []tool.Tool{
				countingGatewayTool{fakeGatewayTool{"calendar", "lookup"}, &lookups},
				countingGatewayTool{fakeGatewayTool{"calendar", "echo"}, &echoes},
			}
			tm := team.New("t")
			lookupCall := session.ToolCall{ID: "c0", Name: "mcp__calendar__lookup", Args: json.RawMessage(`{}`)}
			echoCall := session.ToolCall{ID: "c1", Name: "mcp__calendar__echo", Args: json.RawMessage(`{}`)}
			prov := mockllm.New(mockllm.ToolCallTurn(lookupCall), mockllm.ToolCallTurn(echoCall), mockllm.TextTurn("done"))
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
			if !sawToolDispatched(events, def.Name, "mcp__calendar__lookup") || lookups.Load() != 1 {
				t.Fatalf("the member's gateway tool ran %d times, want once", lookups.Load())
			}
			if sawToolDispatched(events, def.Name, "mcp__calendar__echo") || echoes.Load() != 0 {
				t.Fatalf("the member ran a gateway tool outside its definition's limit %d times", echoes.Load())
			}
		})
	}
}

// TestDefGatewayToolsWarnsOfANamedToolTheServerLacks pins the diagnostic for
// a tool a definition names that its server does not offer, such as one the
// server renamed: it is not offered, and the harness warns once per name.
// A server that offers no tool at all, as when the user has not connected
// it, gets no warning.
func TestDefGatewayToolsWarnsOfANamedToolTheServerLacks(t *testing.T) {
	def := agents.AgentDef{
		Name:       "reader",
		Tools:      []string{"mcp__github__read", "mcp__github__get_pr", "mcp__jira__view"},
		MCPServers: []agents.AgentMCPServer{{Name: "github"}, {Name: "jira"}},
	}
	diag := &captureDiag{}
	got := defGatewayTools(t.Context(), diag, def, []tool.Tool{fakeGatewayTool{"github", "read"}, fakeGatewayTool{"github", "pull_request_get"}})
	if len(got) != 1 || got[0].Spec().Name != "mcp__github__read" {
		t.Fatalf("offered %v, want only mcp__github__read", got)
	}
	if n := diag.warnCount("names an MCP tool its server does not offer"); n != 1 {
		t.Fatalf("%d warnings, want one, for get_pr", n)
	}
	for _, e := range diag.entries {
		if e.level == port.LevelWarn && !slices.Contains(e.args, "get_pr") {
			t.Fatalf("warning %q %v does not name get_pr", e.msg, e.args)
		}
	}
}

// TestDefGatewayToolsKeepsTheSignInTool pins the sign-in rule on both sides
// for a session whose github provider is not connected, so github offers
// only its sign-in tool: an agent whose definition names a tool of github
// and of calendar gets calendar's named tool and github's sign-in tool, its
// route to connect, unless its disallowedTools excludes it, and the broker's
// limit for the same definition allows exactly the tools the harness offers.
// The named tools github does not offer yet draw no warning: its tool list is
// not known until the user connects.
func TestDefGatewayToolsKeepsTheSignInTool(t *testing.T) {
	dir := t.TempDir()
	for name, frontmatter := range map[string]string{
		"github-reader":  "mcpServers: [github, calendar]\ntools: [Read, mcp__github__read, mcp__calendar__echo]\n",
		"no-github-link": "mcpServers: [github, calendar]\ntools: [Read, mcp__github__read, mcp__calendar__echo]\ndisallowedTools: [mcp__github__sign_in]\n",
	} {
		content := "---\nname: " + name + "\ndescription: A " + name + " specialist.\n" + frontmatter + "---\nYou help.\n"
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sessionTools := []tool.Tool{fakeGatewayTool{"github", identitybroker.GatewaySignInTool}, fakeGatewayTool{"calendar", "echo"}}
	records, _, err := definitionloader.Load(t.Context(), definitionloader.Config{Dirs: []string{dir}, Servers: []string{"github", "calendar"}})
	if err != nil {
		t.Fatal(err)
	}
	ceilings := map[string]identitybroker.Ceiling{}
	for _, r := range records {
		ceilings[r.Ref.Name] = r.Ceiling
	}
	discovered, _, err := agents.DirSource{Dir: dir}.Agents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"github-reader":  {"mcp__calendar__echo", "mcp__github__sign_in"},
		"no-github-link": {"mcp__calendar__echo"},
	}
	for _, d := range discovered {
		diag := &captureDiag{}
		var got []string
		for _, gt := range defGatewayTools(t.Context(), diag, d.Def, sessionTools) {
			got = append(got, gt.Spec().Name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want[d.Def.Name]) {
			t.Errorf("%s: the harness offers %v, want %v", d.Def.Name, got, want[d.Def.Name])
		}
		for _, st := range sessionTools {
			ft := st.(fakeGatewayTool)
			if offered := slices.Contains(got, ft.Spec().Name); ceilings[d.Def.Name].Allows(ft.server, ft.name) != offered {
				t.Errorf("%s: the broker allows %s = %v, the harness offers it = %v", d.Def.Name, ft.Spec().Name, !offered, offered)
			}
		}
		if n := diag.warnCount("names an MCP tool its server does not offer"); n != 0 {
			t.Errorf("%s: %d absent-tool warnings for a server that offers only its sign-in tool", d.Def.Name, n)
		}
	}
}

// TestNamedToolsLimitEveryReferencedServer pins the rule for a definition
// that references two servers and names a tool of only one, as a Claude Code
// definition's tools list does: once tools names an MCP tool, it lists every
// MCP tool the agent may call, so the other server's tools are not offered,
// and the broker's limit for the same file allows exactly what the harness
// offers. A definition whose tools list names only built-in tools keeps every
// tool of both servers.
func TestNamedToolsLimitEveryReferencedServer(t *testing.T) {
	dir := t.TempDir()
	for name, frontmatter := range map[string]string{
		"docs-only":     "mcpServers: [context7, github]\ntools: [Read, mcp__context7__query-docs]\n",
		"builtins-only": "mcpServers: [context7, github]\ntools: [Read]\n",
	} {
		content := "---\nname: " + name + "\ndescription: A " + name + " specialist.\n" + frontmatter + "---\nYou help.\n"
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sessionTools := []tool.Tool{
		fakeGatewayTool{"context7", "query-docs"}, fakeGatewayTool{"context7", "resolve-library-id"},
		fakeGatewayTool{"github", "pull_request_read"}, fakeGatewayTool{"github", "pull_request_merge"},
	}
	records, _, err := definitionloader.Load(t.Context(), definitionloader.Config{Dirs: []string{dir}, Servers: []string{"context7", "github"}})
	if err != nil {
		t.Fatal(err)
	}
	ceilings := map[string]identitybroker.Ceiling{}
	for _, r := range records {
		ceilings[r.Ref.Name] = r.Ceiling
	}
	discovered, _, err := agents.DirSource{Dir: dir}.Agents(t.Context())
	if err != nil || len(discovered) != 2 {
		t.Fatalf("harness discovery: %d definitions, %v", len(discovered), err)
	}
	want := map[string][]string{
		"docs-only":     {"mcp__context7__query-docs"},
		"builtins-only": {"mcp__context7__query-docs", "mcp__context7__resolve-library-id", "mcp__github__pull_request_merge", "mcp__github__pull_request_read"},
	}
	for _, d := range discovered {
		var got []string
		for _, gt := range defGatewayTools(t.Context(), port.NopDiagnostics{}, d.Def, sessionTools) {
			got = append(got, gt.Spec().Name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want[d.Def.Name]) {
			t.Errorf("%s: the harness offers %v, want %v", d.Def.Name, got, want[d.Def.Name])
		}
		for _, st := range sessionTools {
			ft := st.(fakeGatewayTool)
			if offered := slices.Contains(got, ft.Spec().Name); ceilings[d.Def.Name].Allows(ft.server, ft.name) != offered {
				t.Errorf("%s: the broker allows %s = %v, the harness offers it = %v", d.Def.Name, ft.Spec().Name, !offered, offered)
			}
		}
	}
	if got := ceilings["docs-only"].String(); got != "context7 only query-docs,sign_in" {
		t.Errorf("docs-only ceiling = %q, want context7 only query-docs,sign_in", got)
	}
}
