package identitybroker

import (
	"strings"
	"testing"
)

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
		effective := tc.child.Intersect(tc.parent)
		if got := effective.String(); got != tc.want {
			t.Errorf("%s: effective = %q, want %q", tc.name, got, tc.want)
		}
		if tc.want == "none" && (effective.GrantsServer("github") || effective.Allows("github", GatewaySignInTool) ||
			checkCeiling(effective, MethodToolsList, "github", "") == nil) {
			t.Errorf("%s: a narrowing that leaves no tool still grants github", tc.name)
		}
		if !effective.Equal(NewCeiling(effective.Servers()...)) {
			t.Errorf("%s: %s does not round-trip through Servers", tc.name, effective)
		}
	}
}
