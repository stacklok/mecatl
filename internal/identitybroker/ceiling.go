package identitybroker

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Ceiling is the limit on an agent's MCP calls: the servers it may call and,
// for each, the tools on that server it may call. The broker checks each
// gateway call against it (design step (6), check 7), and the harness keeps
// an agent's catalogue to it (DefinitionTools). A server is granted in one
// of two forms, as a definition grants it: whole, minus the tools it excludes
// by name, when the definition's tools list names no MCP tool; or only the
// tools it names, minus those it excludes, when it names some. The first form
// needs no server's tool list, which only a signed-in user can list and which
// can differ per user; the second allows no tool the server adds or renames
// later.
//
// A Ceiling is immutable once made, so it can be shared and compared. The
// zero Ceiling allows no call.
type Ceiling struct {
	// servers maps each granted server to the tools on it that it allows.
	servers map[string]serverLimit
	// text is String's result, computed when c is made; empty only for the
	// zero Ceiling, which prints as "none".
	text string
}

// serverLimit is the tools a ceiling allows on one server, by their name on
// the server: only those in only when only is not nil, which is then never
// empty; otherwise every tool not in except. except is nil when only is set:
// a canonical limit has already removed the exclusions from its list.
//
// signIn is a list's sign-in tool, which the list allows beside its tools:
// the server's route to connect, not one of its tools, so it never counts
// toward the list being empty. It is empty for the whole-server form, which
// allows the sign-in tool as any other tool.
type serverLimit struct {
	only   map[string]struct{}
	except map[string]struct{}
	signIn string
}

// allows reports whether l allows tool.
func (l serverLimit) allows(tool string) bool {
	return (l.signIn != "" && tool == l.signIn) || l.allowsTool(tool)
}

// allowsTool reports whether l allows tool as one of the server's tools,
// leaving out a list's sign-in tool.
func (l serverLimit) allowsTool(tool string) bool {
	if l.only != nil {
		_, ok := l.only[tool]
		return ok
	}
	_, excluded := l.except[tool]
	return !excluded
}

// meet returns the limit allowing exactly the tools both l and o allow, and
// false when that is no tool of the server, which only a list can come to:
// a sign-in tool alone does not keep a server granted.
func (l serverLimit) meet(o serverLimit) (serverLimit, bool) {
	if l.only == nil && o.only == nil {
		union := make(map[string]struct{}, len(l.except)+len(o.except))
		maps.Copy(union, l.except)
		maps.Copy(union, o.except)
		return serverLimit{except: union}, true
	}
	list, other := l, o
	if list.only == nil {
		list, other = o, l
	}
	only := maps.Clone(list.only)
	maps.DeleteFunc(only, func(tool string, _ struct{}) bool { return !other.allowsTool(tool) })
	var signIn string
	switch {
	case other.only == nil:
		if _, excluded := other.except[list.signIn]; !excluded {
			signIn = list.signIn
		}
	case list.signIn == other.signIn:
		signIn = list.signIn
	}
	return serverLimit{only: only, signIn: signIn}, len(only) > 0
}

// equal reports whether l and o allow the same tools.
func (l serverLimit) equal(o serverLimit) bool {
	return (l.only == nil) == (o.only == nil) && l.signIn == o.signIn && maps.Equal(l.only, o.only) && maps.Equal(l.except, o.except)
}

// CeilingServer is one server a ceiling grants and the tools on it the
// ceiling allows, by their name on the server, such as "merge_pr" for the
// tool the gateway names "github.merge_pr": with OnlyTools empty, every tool
// but ExceptTools; otherwise each of OnlyTools but ExceptTools, and
// SignInTool unless ExceptTools names it. A non-empty OnlyTools that names
// no tool other than the empty name or SignInTool allows none, sign-in tool
// included. SignInTool is ignored without OnlyTools.
type CeilingServer struct {
	Server      string
	OnlyTools   []string
	ExceptTools []string
	SignInTool  string
}

// limit is s's limit on its server, and false when it allows no tool of the
// server: a list that names no tool, or every name of which is excluded.
// Empty tool names name no tool, and the sign-in tool is kept apart from the
// list.
func (s CeilingServer) limit() (serverLimit, bool) {
	except := toolSet(s.ExceptTools)
	if len(s.OnlyTools) == 0 {
		return serverLimit{except: except}, true
	}
	only := toolSet(s.OnlyTools)
	maps.DeleteFunc(only, func(tool string, _ struct{}) bool {
		_, excluded := except[tool]
		return excluded || tool == s.SignInTool
	})
	signIn := s.SignInTool
	if _, excluded := except[signIn]; excluded {
		signIn = ""
	}
	return serverLimit{only: only, signIn: signIn}, len(only) > 0
}

// toolSet is the non-empty names in tools as a set, nil when there are none.
func toolSet(tools []string) map[string]struct{} {
	var set map[string]struct{}
	for _, tool := range tools {
		if tool == "" {
			continue
		}
		if set == nil {
			set = map[string]struct{}{}
		}
		set[tool] = struct{}{}
	}
	return set
}

// NewCeiling returns the ceiling granting each of servers the tools it
// allows. A server listed twice is granted only what every one of its
// entries allows, and a server with a list of tools all of which are
// excluded is not granted. Blank server names are ignored and server names
// are trimmed, as the harness trims a definition's server references; tool
// names are kept exactly, as the harness matches them exactly, and an empty
// one is ignored.
func NewCeiling(servers ...CeilingServer) Ceiling {
	c := Ceiling{servers: map[string]serverLimit{}}
	refused := map[string]bool{}
	for _, s := range servers {
		name := strings.TrimSpace(s.Server)
		if name == "" || refused[name] {
			continue
		}
		limit, ok := s.limit()
		if prev, listed := c.servers[name]; ok && listed {
			limit, ok = prev.meet(limit)
		}
		if !ok {
			refused[name] = true
			delete(c.servers, name)
			continue
		}
		c.servers[name] = limit
	}
	c.text = c.render()
	return c
}

// GatewaySignInTool is the name, on each gateway server, of the tool the
// gateway lists in place of the server's tools while the user has not
// connected the server's provider. The gateway reserves the name on every
// server: a server's own tool of that name is not listed or routed.
const GatewaySignInTool = "sign_in"

// DefinitionTools is what an agent definition says about its MCP tools,
// with tool names as the harness's catalogue names them,
// mcp__<server>__<tool>: Servers, the servers its mcpServers names by
// reference; Tools, its tools list; and DisallowedTools. SignInTool is the
// name the servers reserve for their sign-in tool, GatewaySignInTool for
// gateway servers, or empty for servers that reserve none.
//
// It is the one rule both the broker's definition loader and the harness
// apply: the gateway tools the harness offers an agent are the tools the
// broker allows it, and the harness limits a definition's other MCP servers
// the same way.
type DefinitionTools struct {
	Servers         []string
	Tools           []string
	DisallowedTools []string
	SignInTool      string
}

// Ceiling resolves d. When d.Tools names no MCP tool, each of d.Servers is
// granted every tool, minus each tool d.DisallowedTools names on it. When
// d.Tools names any MCP tool, it lists the MCP tools d may call, as a
// Claude Code definition's tools list does: each of d.Servers is granted
// only the tools d.Tools names on it, minus those d.DisallowedTools names,
// and a server none of whose tools are named, or whose named tools are all
// excluded, is not granted. A server granted named tools is also granted
// d.SignInTool, unless d.DisallowedTools names it: the sign-in tool is the
// server's route to connect, not one of its tools. An MCP name in d.Tools
// is any name with the mcp__ prefix; one that names no tool, such as
// mcp__github__, grants nothing. Built-in tool names in d.Tools grant
// nothing here. A name that could belong to two of d.Servers, such as
// mcp__git___x for git and git_, applies to both.
func (d DefinitionTools) Ceiling() Ceiling {
	listed := slices.ContainsFunc(d.Tools, func(n string) bool { return strings.HasPrefix(n, "mcp__") })
	grants := make([]CeilingServer, 0, len(d.Servers))
	for _, s := range d.Servers {
		name := strings.TrimSpace(s)
		except := serverToolNames(d.DisallowedTools, name)
		if !listed {
			grants = append(grants, CeilingServer{Server: name, ExceptTools: except})
			continue
		}
		only := serverToolNames(d.Tools, name)
		if len(only) == 0 {
			continue // no tool of this server is named
		}
		grants = append(grants, CeilingServer{Server: name, OnlyTools: only, ExceptTools: except, SignInTool: d.SignInTool})
	}
	return NewCeiling(grants...)
}

// serverToolNames returns the names on server of the catalogue names in
// names that belong to it.
func serverToolNames(names []string, server string) []string {
	prefix := "mcp__" + server + "__"
	var out []string
	for _, n := range names {
		if tool, ok := strings.CutPrefix(n, prefix); ok {
			out = append(out, tool)
		}
	}
	return out
}

// Servers returns the servers c grants, sorted, each with its tools and
// excluded tools sorted. A server granted a list of tools has no excluded
// tools: they are already left out of the list; its sign-in tool, when the
// list allows it, is SignInTool, apart from the list.
func (c Ceiling) Servers() []CeilingServer {
	out := make([]CeilingServer, 0, len(c.servers))
	for _, name := range slices.Sorted(maps.Keys(c.servers)) {
		l := c.servers[name]
		s := CeilingServer{Server: name, ExceptTools: slices.Sorted(maps.Keys(l.except)), SignInTool: l.signIn}
		if l.only != nil {
			s.OnlyTools = slices.Sorted(maps.Keys(l.only))
		}
		out = append(out, s)
	}
	return out
}

// GrantsServer reports whether c grants server at all: whether it allows a
// listing of the server, and any of its tools.
func (c Ceiling) GrantsServer(server string) bool {
	_, ok := c.servers[server]
	return ok
}

// Allows reports whether c allows a call of tool, by its name on server.
func (c Ceiling) Allows(server, tool string) bool {
	l, ok := c.servers[server]
	return ok && l.allows(tool)
}

// intersect returns the ceiling allowing exactly the calls both c and o
// allow: the servers both grant, each with the tools both allow on it. A
// server on which they allow no tool of the server in common is not granted,
// even when both allow its sign-in tool.
func (c Ceiling) intersect(o Ceiling) Ceiling {
	out := Ceiling{servers: map[string]serverLimit{}}
	for name, l := range c.servers {
		other, ok := o.servers[name]
		if !ok {
			continue
		}
		if met, ok := l.meet(other); ok {
			out.servers[name] = met
		}
	}
	out.text = out.render()
	return out
}

// equal reports whether c and o allow the same calls.
func (c Ceiling) equal(o Ceiling) bool {
	return maps.EqualFunc(c.servers, o.servers, serverLimit.equal)
}

// String is c in a canonical form for records: each granted server, sorted,
// followed by the only tools it allows or by the tools it excludes, as in
// "calendar; github only pull_request_get,pull_request_list; jira except
// delete_issue". A tool name other than letters, digits, '_', '-', and '.'
// is quoted as a Go string, so a name holding a separator cannot be read as
// two. Server names are gateway server names, which hold none. It is "none"
// for a ceiling that grants nothing.
func (c Ceiling) String() string {
	if c.text == "" {
		return "none"
	}
	return c.text
}

// render builds String's canonical form from c's servers; a Ceiling is
// immutable, so it is built once, where c is made.
func (c Ceiling) render() string {
	servers := c.Servers()
	if len(servers) == 0 {
		return "none"
	}
	parts := make([]string, len(servers))
	for i, s := range servers {
		parts[i] = s.Server
		switch {
		case s.OnlyTools != nil:
			// The sign-in tool is recorded with the list it goes with.
			tools := s.OnlyTools
			if s.SignInTool != "" {
				tools = slices.Sorted(slices.Values(append(slices.Clone(tools), s.SignInTool)))
			}
			parts[i] += " only " + recordToolNames(tools)
		case len(s.ExceptTools) > 0:
			parts[i] += " except " + recordToolNames(s.ExceptTools)
		}
	}
	return strings.Join(parts, "; ")
}

// recordToolNames is tools as String records them, comma-separated.
func recordToolNames(tools []string) string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = recordToolName(tool)
	}
	return strings.Join(names, ",")
}

// recordToolName is tool as String records it: bare when it is letters,
// digits, '_', '-', and '.', quoted otherwise.
func recordToolName(tool string) string {
	for _, r := range tool {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.' {
			return strconv.Quote(tool)
		}
	}
	return tool
}

// checkCeiling is design step (6) check 7: the acting agent's stored
// effective ceiling allows the call's exact server and tool, by its name on
// the server, or, for a listing, the server. Its refusal does not name the
// ceiling, which can hold a parent's exclusions; the decision record does.
//
// Shortcut: the ceiling is a plain set check, not generated Cedar policy, and decision records name no policy revision; removed by #2849, which also replaces the Ceiling value and its intersection with generated policy.
func checkCeiling(c Ceiling, method, server, tool string) error {
	switch {
	case method == MethodToolsList && c.GrantsServer(server):
		return nil
	case method == MethodToolsCall && c.Allows(server, tool):
		return nil
	}
	return deniedError("the agent's tool limit does not allow the call")
}
