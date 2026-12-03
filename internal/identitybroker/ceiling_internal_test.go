package identitybroker

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func TestCeilingAllowsExactPairs(t *testing.T) {
	c := NewCeiling(CeilingServer{Server: "github", ExceptTools: []string{"merge_pr"}}, CeilingServer{Server: "calendar"})
	for _, tc := range []struct {
		server, tool string
		want         bool
	}{
		{"github", "read_pr", true},
		{"github", "merge_pr", false},
		{"calendar", "merge_pr", true}, // the same tool name on another server is its own pair
		{"slack", "read_pr", false},    // a server the ceiling does not grant
	} {
		if got := c.Allows(tc.server, tc.tool); got != tc.want {
			t.Errorf("allows(%q, %q) = %v, want %v", tc.server, tc.tool, got, tc.want)
		}
	}
	if (Ceiling{}).Allows("github", "read_pr") || NewCeiling().GrantsServer("github") {
		t.Fatal("an empty ceiling allows a call")
	}
	if got := c.String(); got != "calendar; github except merge_pr" {
		t.Fatalf("String = %q", got)
	}
	if got := (Ceiling{}).String(); got != "none" {
		t.Fatalf("empty String = %q", got)
	}
}

// TestCeilingMatchesToolNamesExactly keeps tool names as given, as the
// harness matches a definition's exclusions: case, surrounding spaces, dots,
// and underscores are part of the name.
func TestCeilingMatchesToolNamesExactly(t *testing.T) {
	c := NewCeiling(CeilingServer{Server: " github ", ExceptTools: []string{" merge", "Delete", "pr.merge", "_x"}})
	for _, tc := range []struct {
		tool string
		want bool
	}{
		{"merge", true}, // " merge" is another name
		{" merge", false},
		{"delete", true}, // case matters
		{"Delete", false},
		{"pr.merge", false},
		{"pr", true},
		{"_x", false},
		{"x", true},
	} {
		if got := c.Allows("github", tc.tool); got != tc.want {
			t.Errorf("Allows(github, %q) = %v, want %v", tc.tool, got, tc.want)
		}
	}
}

// TestCeilingStringIsUnambiguous quotes a tool name holding a separator, so
// a recorded ceiling reads back one way.
func TestCeilingStringIsUnambiguous(t *testing.T) {
	c := NewCeiling(
		CeilingServer{Server: "github", ExceptTools: []string{"a,b", "c; calendar", "x except y", "pr.merge"}},
		CeilingServer{Server: "calendar"},
	)
	want := `calendar; github except "a,b","c; calendar",pr.merge,"x except y"`
	if got := c.String(); got != want {
		t.Fatalf("String = %s, want %s", got, want)
	}
}

// TestCheckCeilingRefusalHidesTheCeiling keeps the ceiling, which can hold
// a parent's exclusions, out of the refusal the caller sees.
func TestCheckCeilingRefusalHidesTheCeiling(t *testing.T) {
	c := NewCeiling(CeilingServer{Server: "github", ExceptTools: []string{"secret_parent_exclusion"}})
	err := checkCeiling(c, MethodToolsCall, "github", "secret_parent_exclusion")
	if err == nil || strings.Contains(err.Error(), "secret_parent_exclusion") || strings.Contains(err.Error(), "github") {
		t.Fatalf("refusal = %v, want one that names no part of the ceiling", err)
	}
}

func TestCheckCeilingListsOnlyGrantedServers(t *testing.T) {
	c := NewCeiling(CeilingServer{Server: "github", ExceptTools: []string{"merge_pr"}})
	if err := checkCeiling(c, MethodToolsList, "github", ""); err != nil {
		t.Fatalf("listing a granted server: %v", err)
	}
	if err := checkCeiling(c, MethodToolsList, "calendar", ""); err == nil {
		t.Fatal("listing a server the ceiling does not grant was allowed")
	}
	if err := checkCeiling(c, MethodToolsCall, "github", "merge_pr"); err == nil {
		t.Fatal("an excluded tool was allowed")
	}
	if err := checkCeiling(c, MethodToolsCall, "github", "read_pr"); err != nil {
		t.Fatalf("a granted tool: %v", err)
	}
	if err := checkCeiling(c, "resources/read", "github", "read_pr"); err == nil {
		t.Fatal("an unknown method was allowed")
	}
}

// TestCeilingIntersectionIsWithinBoth is the design's property test: an
// effective ceiling, a definition's intersected with a parent's, allows a
// call only when both do, and every call both allow, whichever form each
// grants a server in; and it grants a server only when it allows a tool on
// it, so a listing is never allowed where no call is.
func TestCeilingIntersectionIsWithinBoth(t *testing.T) {
	servers := []string{"github", "calendar", "slack"}
	tools := []string{"read", "write", "merge", "delete", GatewaySignInTool}
	r := rand.New(rand.NewPCG(1, 2))
	random := func() Ceiling {
		var grants []CeilingServer
		for _, s := range servers {
			if r.IntN(3) == 0 {
				continue
			}
			g := CeilingServer{Server: s}
			named := r.IntN(2) == 0
			if named && r.IntN(2) == 0 {
				g.SignInTool = GatewaySignInTool
			}
			for _, tool := range tools {
				// The gateway reserves the sign-in tool's name, so a list holds it
				// only as its sign-in tool, never as one of the server's tools.
				if named && r.IntN(2) == 0 && (tool != GatewaySignInTool || g.SignInTool != "") {
					g.OnlyTools = append(g.OnlyTools, tool)
				}
				if r.IntN(3) == 0 {
					g.ExceptTools = append(g.ExceptTools, tool)
				}
			}
			grants = append(grants, g)
		}
		return NewCeiling(grants...)
	}
	for range 500 {
		definition, parent := random(), random()
		effective := definition.intersect(parent)
		for _, s := range append(servers, "other") {
			for _, tool := range append(tools, "other") {
				want := definition.Allows(s, tool) && parent.Allows(s, tool)
				got := effective.Allows(s, tool)
				// A server left with no tool of its own drops its sign-in tool
				// too, so there the effective ceiling may allow less than both.
				if tool == GatewaySignInTool && !got && want && !slices.ContainsFunc(tools, func(t string) bool { return t != GatewaySignInTool && effective.Allows(s, t) }) {
					continue
				}
				if got != want {
					t.Fatalf("definition %s, parent %s: effective %s allows(%s, %s) = %v, want %v", definition, parent, effective, s, tool, got, want)
				}
			}
		}
		for _, s := range effective.Servers() {
			// The sign-in tool alone does not keep a server granted.
			if !slices.ContainsFunc(append(tools, "other"), func(tool string) bool { return tool != GatewaySignInTool && effective.Allows(s.Server, tool) }) {
				t.Fatalf("definition %s, parent %s: effective %s grants %s with no tool", definition, parent, effective, s.Server)
			}
		}
		if !effective.equal(parent.intersect(definition)) || !effective.equal(NewCeiling(effective.Servers()...)) {
			t.Fatalf("intersection of %s and %s is not symmetric", definition, parent)
		}
	}
}

// TestScheduleToolsKeepWhatTheCeilingAllows: a schedule's tool list keeps
// the listed tools the definition's ceiling allows, dropping an excluded
// tool and a server the ceiling does not grant, and its ceiling keeps only
// the servers left with a tool, so a server that listed none, or only
// excluded ones, is left out. The tool list prints one entry per server.
func TestScheduleToolsKeepWhatTheCeilingAllows(t *testing.T) {
	def := NewCeiling(
		CeilingServer{Server: "github", ExceptTools: []string{"merge_pr"}},
		CeilingServer{Server: "calendar"}, CeilingServer{Server: "jira"}, CeilingServer{Server: "slack", ExceptTools: []string{"post"}},
	)
	ceiling, tools := scheduleTools(def, map[string][]string{
		"github":   {"list_issues", "merge_pr", "create_issue"},
		"jira":     {"get,issue"},
		"calendar": {},
		"slack":    {"post"},
		"unrouted": {"read"},
	})
	if got := ceiling.String(); got != "github except merge_pr; jira" {
		t.Fatalf("ceiling = %q, want github, still excluding merge_pr, and jira", got)
	}
	if got := tools.String(); got != `github=create_issue,list_issues; jira="get,issue"` {
		t.Fatalf("tool list = %q", got)
	}
	for _, tc := range []struct {
		server, tool string
		want         bool
	}{
		{"github", "list_issues", true},
		{"github", "merge_pr", false},    // excluded by the ceiling
		{"github", "delete_repo", false}, // allowed by the ceiling, not listed
		{"jira", "get,issue", true},
		{"slack", "post", false},
		{"unrouted", "read", false},
	} {
		if got := tools.Allows(tc.server, tc.tool); got != tc.want {
			t.Errorf("Allows(%q, %q) = %v, want %v", tc.server, tc.tool, got, tc.want)
		}
	}
	if got := (ToolList{}).String(); got != "none" || (ToolList{}).Allows("github", "list_issues") {
		t.Fatalf("the zero tool list prints %q or allows a call", got)
	}

	// A tool is listed for its server only, not for another that lists
	// other tools.
	_, perServer := scheduleTools(NewCeiling(CeilingServer{Server: "github"}, CeilingServer{Server: "calendar"}), map[string][]string{
		"github": {"pull_request_read"}, "calendar": {"list_events"},
	})
	if perServer.Allows("calendar", "pull_request_read") || perServer.Allows("github", "list_events") ||
		!perServer.Allows("github", "pull_request_read") || !perServer.Allows("calendar", "list_events") {
		t.Fatalf("tool list %s allows a tool on a server that did not list it", perServer)
	}

	// The gateway's sign-in tool, which the ceiling allows, is never on the
	// list: a server that listed only it is left out, and beside real tools
	// it is dropped.
	signInCeiling, signIn := scheduleTools(NewCeiling(CeilingServer{Server: "github"}, CeilingServer{Server: "calendar"}), map[string][]string{
		"github": {GatewaySignInTool}, "calendar": {"list_events", GatewaySignInTool},
	})
	if got := signInCeiling.String(); got != "calendar" {
		t.Fatalf("ceiling = %q, want calendar only", got)
	}
	if got := signIn.String(); got != "calendar=list_events" {
		t.Fatalf("tool list = %q, want calendar's list_events only", got)
	}

	// A definition that names tools keeps only the named tools the server
	// listed: a listed tool it does not name, and its sign-in tool, stay off
	// the list, and a server none of whose named tools were listed is left out.
	named := DefinitionTools{
		Servers:    []string{"github", "jira"},
		Tools:      []string{"mcp__github__pull_request_list", "mcp__github__pull_request_get", "mcp__jira__get_issue"},
		SignInTool: GatewaySignInTool,
	}.Ceiling()
	namedCeiling, namedTools := scheduleTools(named, map[string][]string{
		"github": {"pull_request_list", "merge_pr", GatewaySignInTool},
		"jira":   {"create_issue"},
	})
	if got := namedTools.String(); got != "github=pull_request_list" {
		t.Fatalf("tool list = %q, want github's named and listed pull_request_list only", got)
	}
	if namedCeiling.GrantsServer("jira") || !namedCeiling.GrantsServer("github") || namedCeiling.Allows("github", "merge_pr") {
		t.Fatalf("ceiling = %s, want github's named tools only and no jira", namedCeiling)
	}
}

// TestNewToolListNormalizes: NewToolList merges a server listed twice and
// ignores blank names and servers left with no tool. Its round trip through
// Servers is TestScheduleSetupKeepsTheListedTools'.
func TestNewToolListNormalizes(t *testing.T) {
	got := NewToolList(
		ToolListServer{Server: " github ", Tools: []string{"list_issues"}}, ToolListServer{Server: "github", Tools: []string{"create_issue", ""}},
		ToolListServer{Server: "", Tools: []string{"read"}}, ToolListServer{Server: "calendar"},
	)
	if got.String() != "github=create_issue,list_issues" {
		t.Fatalf("NewToolList = %s, want github's two tools only", got)
	}
}

// TestCeilingNamedToolsAllowOnlyThose pins the named form: a server granted
// a list allows each listed tool, minus the excluded ones, and no other, so a
// tool the server adds or renames later is outside the ceiling; its record
// names the list; and a list whose tools are all excluded grants no server.
func TestCeilingNamedToolsAllowOnlyThose(t *testing.T) {
	c := NewCeiling(
		CeilingServer{Server: "github", OnlyTools: []string{"pull_request_list", "pull_request_get", "merge_pr"}, ExceptTools: []string{"merge_pr"}},
		CeilingServer{Server: "calendar", ExceptTools: []string{"delete"}},
		CeilingServer{Server: "jira", OnlyTools: []string{"close"}, ExceptTools: []string{"close"}},
	)
	for _, tc := range []struct {
		server, tool string
		want         bool
	}{
		{"github", "pull_request_get", true},
		{"github", "pull_request_list", true},
		{"github", "merge_pr", false},            // listed and excluded
		{"github", "pull_request_create", false}, // added by the server later
		{"github", "pull_request_read", false},   // pull_request_get, renamed
		{"calendar", "anything", true},
		{"calendar", "delete", false},
		{"jira", "close", false},
	} {
		if got := c.Allows(tc.server, tc.tool); got != tc.want {
			t.Errorf("Allows(%q, %q) = %v, want %v", tc.server, tc.tool, got, tc.want)
		}
	}
	if c.GrantsServer("jira") {
		t.Error("a list emptied by exclusions still grants its server")
	}
	if got, want := c.String(), "calendar except delete; github only pull_request_get,pull_request_list"; got != want {
		t.Fatalf("String = %q, want %q", got, want)
	}
	if got := NewCeiling(CeilingServer{Server: "github", OnlyTools: []string{"a,b", "x only y"}}).String(); got != `github only "a,b","x only y"` {
		t.Fatalf("String = %s", got)
	}
	// A list that names only the empty name names no tool, so it grants
	// nothing rather than the whole server.
	if c := NewCeiling(CeilingServer{Server: "github", OnlyTools: []string{""}}); c.GrantsServer("github") || c.Allows("github", "x") {
		t.Fatalf("a list naming no tool grants %s", c)
	}
}

// TestCeilingServerListedTwiceGetsWhatBothAllow pins NewCeiling's rule for a
// server listed twice: it is granted what every entry allows, in either form.
func TestCeilingServerListedTwiceGetsWhatBothAllow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []CeilingServer
		want    string
	}{
		{"two exclusions", []CeilingServer{{Server: "g", ExceptTools: []string{"a"}}, {Server: "g", ExceptTools: []string{"b"}}}, "g except a,b"},
		{"list and whole", []CeilingServer{{Server: "g", OnlyTools: []string{"a", "b"}}, {Server: "g", ExceptTools: []string{"b"}}}, "g only a"},
		{"two lists", []CeilingServer{{Server: "g", OnlyTools: []string{"a", "b"}}, {Server: "g", OnlyTools: []string{"b", "c"}}}, "g only b"},
		{"disjoint lists", []CeilingServer{{Server: "g", OnlyTools: []string{"a"}}, {Server: "g", OnlyTools: []string{"b"}}}, "none"},
		{"refused stays refused", []CeilingServer{{Server: "g", OnlyTools: []string{"a"}}, {Server: "g", OnlyTools: []string{"b"}}, {Server: "g"}}, "none"},
	} {
		if got := NewCeiling(tc.entries...).String(); got != tc.want {
			t.Errorf("%s: String = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestDefinitionToolsCeiling pins the one rule the broker and the harness
// share: with no MCP name in Tools, every server is granted whole; with any,
// Tools lists the only MCP tools allowed, so a server none of whose tools it
// names gets none; built-in names grant nothing; exclusions subtract in both
// forms.
func TestDefinitionToolsCeiling(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    DefinitionTools
		want string
	}{
		{"no servers", DefinitionTools{Tools: []string{"mcp__github__read"}}, "none"},
		{"built-ins only", DefinitionTools{Servers: []string{"github"}, Tools: []string{"Read", "Grep"}}, "github"},
		// Once tools names an MCP tool, it lists every MCP tool the definition
		// may call: a server none of whose tools it names gets none.
		{"named", DefinitionTools{Servers: []string{"github", "calendar"}, Tools: []string{"Read", "mcp__github__read"}}, "github only read"},
		{"one server named of two", DefinitionTools{Servers: []string{"context7", "github"}, Tools: []string{"Read", "mcp__context7__query-docs"}, SignInTool: GatewaySignInTool}, "context7 only query-docs,sign_in"},
		{"excluded inside a list", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__read", "mcp__github__merge"}, DisallowedTools: []string{"mcp__github__merge"}}, "github only read"},
		{"all excluded", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__merge"}, DisallowedTools: []string{"mcp__github__merge"}}, "none"},
		{"empty name", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__"}}, "none"},
		{"other server named", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__slack__post"}}, "none"},
		{"ambiguous name narrows both", DefinitionTools{Servers: []string{"git", "git_"}, Tools: []string{"mcp__git___x"}}, "git only _x; git_ only x"},
		{"server listed twice", DefinitionTools{Servers: []string{"github", " github "}, Tools: []string{"mcp__github__read"}}, "github only read"},
		// A gateway server limited to named tools keeps its sign-in tool, its
		// route to connect, unless excluded; a server granted whole has it
		// anyway, and a list that allows no tool still grants nothing.
		{"sign-in kept", DefinitionTools{Servers: []string{"github", "calendar"}, Tools: []string{"mcp__github__read"}, SignInTool: GatewaySignInTool}, "github only read,sign_in"},
		{"sign-in excluded", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__read"}, DisallowedTools: []string{"mcp__github__sign_in"}, SignInTool: GatewaySignInTool}, "github only read"},
		{"sign-in named", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__read", "mcp__github__sign_in"}, SignInTool: GatewaySignInTool}, "github only read,sign_in"},
		{"sign-in with all excluded", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__merge"}, DisallowedTools: []string{"mcp__github__merge"}, SignInTool: GatewaySignInTool}, "none"},
		{"sign-in with empty name", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__"}, SignInTool: GatewaySignInTool}, "none"},
		{"sign-in alone", DefinitionTools{Servers: []string{"github"}, Tools: []string{"mcp__github__sign_in"}, SignInTool: GatewaySignInTool}, "none"},
		{"sign-in whole server", DefinitionTools{Servers: []string{"github"}, DisallowedTools: []string{"mcp__github__merge"}, SignInTool: GatewaySignInTool}, "github except merge"},
	} {
		if got := tc.d.Ceiling().String(); got != tc.want {
			t.Errorf("%s: Ceiling = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestCeilingSignInToolDoesNotKeepANarrowedServer pins how a list's sign-in
// tool meets another limit: it is the server's route to connect, not one of
// its tools, so a narrowing that leaves no tool of the server drops the
// server, listing included, sign-in tool or not; otherwise the sign-in tool
// stays only where both sides allow it.
func TestCeilingSignInToolDoesNotKeepANarrowedServer(t *testing.T) {
	list := func(tools ...string) Ceiling {
		return NewCeiling(CeilingServer{Server: "github", OnlyTools: tools, SignInTool: GatewaySignInTool})
	}
	for _, tc := range []struct {
		name          string
		child, parent Ceiling
		want          string
	}{
		{"disjoint lists", list("a"), list("b"), "none"},
		{"list against exclusion of its tool", list("a"), NewCeiling(CeilingServer{Server: "github", ExceptTools: []string{"a"}}), "none"},
		{"list against exclusion of sign-in", list("a"), NewCeiling(CeilingServer{Server: "github", ExceptTools: []string{GatewaySignInTool}}), "github only a"},
		{"shared tool", list("a", "b"), list("b", "c"), "github only b,sign_in"},
		{"list without sign-in", list("a", "b"), NewCeiling(CeilingServer{Server: "github", OnlyTools: []string{"b"}}), "github only b"},
	} {
		effective := tc.child.intersect(tc.parent)
		if got := effective.String(); got != tc.want {
			t.Errorf("%s: effective = %q, want %q", tc.name, got, tc.want)
		}
		if tc.want == "none" && (effective.GrantsServer("github") || effective.Allows("github", GatewaySignInTool) ||
			checkCeiling(effective, MethodToolsList, "github", "") == nil) {
			t.Errorf("%s: a narrowing that leaves no tool still grants github", tc.name)
		}
		if !effective.equal(NewCeiling(effective.Servers()...)) {
			t.Errorf("%s: %s does not round-trip through Servers", tc.name, effective)
		}
	}
}
