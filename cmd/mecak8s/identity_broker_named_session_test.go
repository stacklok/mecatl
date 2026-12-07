package main

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/definitionloader"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// offeredTools is a mock model that records the tools each request offers,
// in order, and answers from inner.
type offeredTools struct {
	inner    port.LLMProvider
	mu       sync.Mutex
	requests [][]string
	// before, when set, sees each request after it is recorded and before
	// inner answers it; blocking in it pauses the run that sent it.
	before func(context.Context, port.LLMRequest)
}

func (o *offeredTools) Capabilities() port.ProviderCapabilities { return o.inner.Capabilities() }

func (o *offeredTools) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	names := make([]string, 0, len(req.Tools))
	for _, spec := range req.Tools {
		names = append(names, spec.Name)
	}
	o.mu.Lock()
	o.requests = append(o.requests, names)
	o.mu.Unlock()
	if o.before != nil {
		o.before(ctx, req)
	}
	return o.inner.Stream(ctx, req)
}

// since returns the tool lists of the requests after the first n.
func (o *offeredTools) since(n int) [][]string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.requests[n:])
}

func (o *offeredTools) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.requests)
}

// calendarSince returns the calendar gateway tools the requests after the
// first n offered, each once, sorted.
func (o *offeredTools) calendarSince(n int) []string {
	var tools []string
	for _, req := range o.since(n) {
		for _, name := range req {
			if strings.HasPrefix(name, "mcp__calendar__") && !slices.Contains(tools, name) {
				tools = append(tools, name)
			}
		}
	}
	slices.Sort(tools)
	return tools
}

// TestIdentityBrokerNamedSessionGetsItsDefinitionsGatewayTools runs sessions
// created with a named agent definition through mecak8s's startup, the real
// AS-1 and AS-2, and the embedded vMCP (#2938). The main agent of a session
// whose definition references the gateway's server is offered its tool and
// calls it under its own identity; it is never offered the notes server's
// tool, a broker route that acts as the session. One whose definition
// excludes the tool by name, and one that references no server, are never
// offered it, so their calls never reach the gateway. Its stand-ins are
// listed on TestIdentityBrokerGatewayCallAgainstRealAS1.
func TestIdentityBrokerNamedSessionGetsItsDefinitionsGatewayTools(t *testing.T) {
	agents := t.TempDir()
	for name, frontmatter := range map[string]string{
		"calendar-reader": "mcpServers: [calendar, notes]\n",
		"no-echo":         "mcpServers: [calendar]\ndisallowedTools: [mcp__calendar__echo]\n",
		"no-servers":      "",
	} {
		content := "---\nname: " + name + "\ndescription: A " + name + " specialist.\n" + frontmatter + "---\nYou help.\n"
		if err := os.WriteFile(filepath.Join(agents, name+".md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(t.TempDir(), "script.json")
	model := &offeredTools{inner: newLateScript(script)}
	diag := &gatewayCallDiagnostics{}
	// Named definitions run only in sessions with a workspace, and the broker
	// allows one only through a placement provider, so sessions use the Redis
	// filesystem.
	mr := miniredis.RunT(t)
	gw := serveConnectedGatewayIdentityBroker(t, notesRoute(t),
		[]string{"--agents-dir", agents, "--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
		func(cfg *app.Config) {
			cfg.MockProvider = model
			cfg.Diagnostics = diag
		})
	// createNamed creates a session running agent. AS-1 converts an access
	// token at one session open, so Alice signs in for each, as mecatui gets
	// a fresh token for each; it returns the session and her token.
	createNamed := func(agent string) (string, string) {
		t.Helper()
		token := gw.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value()
		status, body := apiCall(t, http.MethodPost, gw.api+"/v1/sessions", token, `{"agent_definition_name":"`+agent+`"}`)
		var created struct {
			ID    string `json:"session_id"`
			Agent string `json:"resolved_agent_definition_name"`
		}
		if status != http.StatusCreated && status != http.StatusOK || json.Unmarshal([]byte(body), &created) != nil || created.ID == "" || created.Agent != agent {
			t.Fatalf("create a session running %s: status %d: %s", agent, status, body)
		}
		return created.ID, token
	}
	notesTurn := `{"tool_calls":[{"id":"reader-notes","name":"mcp__notes__ping","args":{}}]}`
	turns := append([]string{
		gatewayTurn("reader-call"), notesTurn, scriptText,
		gatewayTurn("excluded-call"), scriptText,
		gatewayTurn("serverless-call"), scriptText,
	}, slices.Repeat([]string{scriptText}, 20)...)
	if err := os.WriteFile(script, []byte(`{"turns":[`+strings.Join(turns, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// offered fails t unless every request since the first n offered the
	// gateway's echo tool exactly when want says, and never the notes tool.
	offered := func(n int, sessionName string, want bool) {
		t.Helper()
		requests := model.since(n)
		if len(requests) == 0 {
			t.Fatalf("%s: the model got no request", sessionName)
		}
		for i, tools := range requests {
			if slices.Contains(tools, "mcp__calendar__echo") != want || slices.Contains(tools, "mcp__notes__ping") {
				t.Fatalf("%s: request %d offered %v; want mcp__calendar__echo %v and never mcp__notes__ping", sessionName, i+1, tools, want)
			}
		}
	}

	reader, token := createNamed("calendar-reader")
	n := model.count()
	promptApprovingAsks(t, gw.api, token, reader, "call the calendar", nil)
	offered(n, "calendar-reader", true)
	ops := diag.operations(reader)
	if len(ops) != 1 {
		t.Fatalf("calendar-reader made %d gateway calls, want 1", len(ops))
	}
	gw.wantCompletedCall(t, ops[0], diag.call(ops[0]))
	// The one ID-JAG names as its actor the agent registered as the
	// session's main agent, running calendar-reader: registering that
	// instance again under its definition returns the same agent. The
	// broker's check of a named root against its own definition's limit is
	// pinned by TestAuthorizeCallChecksANamedRootsOwnCeiling.
	issued := gw.idjags(t)
	if len(issued) != 1 {
		t.Fatalf("AS-1 issued %d ID-JAGs, want one for the session's main agent", len(issued))
	}
	opened, ok, err := gw.built.IdentityBroker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: reader})
	if err != nil || !ok {
		t.Fatalf("FindSession = %v, %v; want calendar-reader's broker session", ok, err)
	}
	// The broker refuses an instance registering again under another
	// definition, so only the definition it registered with returns it.
	records, _, err := definitionloader.Load(t.Context(), definitionloader.Config{Dirs: []string{agents}})
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]identitybroker.DefinitionRef{}
	for _, r := range records {
		refs[r.Ref.Source+"/"+r.Ref.Name] = r.Ref
	}
	again := func(def identitybroker.DefinitionRef) (identitybroker.Registration, error) {
		return gw.built.IdentityBroker.RegisterAgent(t.Context(), identitybroker.RegisterAgentRequest{
			SessionID: opened.ID, HostSessionID: reader, Owner: opened.Owner, Incarnation: opened.Incarnation, Definition: def,
		})
	}
	if _, err := again(refs[identitybroker.SourceSystem+"/"+identitybroker.BuiltinMain]); err == nil {
		t.Fatal("calendar-reader's main agent registered again as system/main; want it held to the definition it registered with")
	}
	registered, err := again(refs[identitybroker.SourceGlobal+"/calendar-reader"])
	if err != nil {
		t.Fatalf("register calendar-reader's main agent again under its definition: %v", err)
	}
	if actor := issued[0]["act"].(map[string]any)["sub"]; actor != registered.Agent.Subject {
		t.Fatalf("the ID-JAG's actor is %v, want calendar-reader's main agent %s", actor, registered.Agent.Subject)
	}
	gw.wantCalendarResult(t, session.SessionID(reader), "reader-call")
	if res := gw.toolResult(t, session.SessionID(reader), "reader-notes"); !res.IsError {
		t.Fatalf("calendar-reader's notes call = %+v, want an error for a tool missing from its catalog", res)
	}

	for _, tc := range []struct{ agent, call string }{
		{"no-echo", "excluded-call"},
		{"no-servers", "serverless-call"},
	} {
		id, token := createNamed(tc.agent)
		n := model.count()
		promptApprovingAsks(t, gw.api, token, id, "call the calendar", nil)
		offered(n, tc.agent, false)
		if ops := diag.operations(id); len(ops) != 0 {
			t.Fatalf("%s made %d gateway calls, want none", tc.agent, len(ops))
		}
		if res := gw.toolResult(t, session.SessionID(id), session.ToolCallID(tc.call)); !res.IsError {
			t.Fatalf("%s's gateway call = %+v, want an error for a tool missing from its catalog", tc.agent, res)
		}
	}
	if issued := gw.idjags(t); len(issued) != 1 {
		t.Fatalf("AS-1 issued %d ID-JAGs, want only calendar-reader's", len(issued))
	}
	gw.wantCalendarRan(t, 1)
}
