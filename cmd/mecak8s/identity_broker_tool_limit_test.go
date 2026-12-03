package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// TestIdentityBrokerNamedHelperGetsItsDefinitionsGatewayTools runs subagents
// that run named definitions through mecak8s's startup, the real AS-1 and
// AS-2, and the embedded vMCP (#2842). One referencing the gateway's server
// calls its tool under its own identity; one that excludes the tool by name
// and one that references no server do not get it, so they never reach the
// gateway, matching the ceilings the broker resolved for them. One that
// names the tool in its tools list calls it too; one that names only a tool
// the server does not offer, as after a rename, does not get the server's
// tool, and the broker checks its call against that list. Its stand-ins are
// listed on TestIdentityBrokerGatewayCallAgainstRealAS1.
func TestIdentityBrokerNamedHelperGetsItsDefinitionsGatewayTools(t *testing.T) {
	agents := t.TempDir()
	for name, frontmatter := range map[string]string{
		"calendar-reader": "mcpServers: [calendar]\n",
		"no-echo":         "mcpServers: [calendar]\ndisallowedTools: [mcp__calendar__echo]\n",
		"no-servers":      "",
		"echo-only":       "mcpServers: [calendar]\ntools: [Read, mcp__calendar__echo]\n",
		"renamed-echo":    "mcpServers: [calendar]\ntools: [Read, mcp__calendar__echo_v2]\n",
	} {
		content := "---\nname: " + name + "\ndescription: A " + name + " specialist.\n" + frontmatter + "---\nYou help.\n"
		if err := os.WriteFile(filepath.Join(agents, name+".md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Named definitions run only in sessions with a workspace, and the broker
	// allows one only through a placement provider, so sessions use the Redis
	// filesystem.
	mr := miniredis.RunT(t)
	d := serveDelegationsWith(t, "--agents-dir", agents, "--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem")
	subagent := func(id, agent string) string {
		return `{"tool_calls":[{"id":"` + id + `","name":"Subagent","args":{"prompt":"call the calendar","agent":"` + agent + `"}}]}`
	}
	// Each child calls the tool, then answers; the main agent starts the
	// next child.
	d.writeScript(t, gatewayTurn("main-call"),
		subagent("reader", "calendar-reader"), gatewayTurn("reader-call"), scriptText,
		subagent("excluded", "no-echo"), gatewayTurn("excluded-call"), scriptText,
		subagent("serverless", "no-servers"), gatewayTurn("serverless-call"), scriptText,
		subagent("named", "echo-only"), gatewayTurn("named-call"), scriptText,
		subagent("renamed", "renamed-echo"), gatewayTurn("renamed-call"), scriptText)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)

	// Only the main agent's, the calendar reader's, and the echo-only
	// agent's calls reached the gateway, the helpers' under their own
	// identities.
	d.wantHelperGatewayCalls(t, 2)
	if ops := d.diag.operations(d.session); len(ops) != 3 {
		t.Fatalf("%d gateway calls, want the main agent's, the calendar reader's, and the echo-only agent's", len(ops))
	}
	result := func(id session.SessionID, call session.ToolCallID) session.ToolResult {
		t.Helper()
		return d.toolResult(t, id, call)
	}
	for delegate, call := range map[session.ToolCallID]session.ToolCallID{"excluded": "excluded-call", "serverless": "serverless-call", "renamed": "renamed-call"} {
		// The parent's Subagent result names the child's session.
		_, child, ok := strings.Cut(result(session.SessionID(d.session), delegate).Content, "agentId: ")
		if !ok {
			t.Fatalf("the %s Subagent result names no child session", delegate)
		}
		child, _, _ = strings.Cut(child, "\n")
		if res := result(session.SessionID(child), call); !res.IsError {
			t.Fatalf("%s's gateway tool call = %+v, want an error for a tool missing from its catalog", delegate, res)
		}
	}

	// The broker resolved the echo-only definition to its list, not to the
	// whole server: the decision on its call names the list, and the
	// decisions on the others' calls of the same tool name the whole server.
	d.built.Close() // sends the records still queued
	want := map[string]string{"main-call": "calendar", "reader-call": "calendar", "named-call": "calendar only echo,sign_in"}
	if got := allowedCeilings(t, d.auditFile); !maps.Equal(got, want) {
		t.Fatalf("allowed decisions' ceilings by tool call = %v, want %v", got, want)
	}
}

// allowedCeilings returns the ceiling each of the broker's allowed tool
// decisions in the audit file at path was checked against, by the tool
// call it decided.
func allowedCeilings(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the audit file: %v", err)
	}
	ceilings := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(raw[:bytes.LastIndexByte(raw, '\n')+1]))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var ev struct {
			Type      string `json:"type"`
			Outcome   string `json:"outcome"`
			Component string `json:"component"`
			Data      struct {
				Ceiling         string `json:"ceiling"`
				TranscriptPoint struct {
					ToolCallID string `json:"tool_call_id"`
				} `json:"transcript_point"`
			} `json:"data"`
		}
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("audit line %q is not JSON: %v", sc.Text(), err)
		}
		if ev.Component == auditsink.Component && ev.Type == identitybroker.TypeToolDecision && ev.Outcome == "success" {
			if _, dup := ceilings[ev.Data.TranscriptPoint.ToolCallID]; dup {
				t.Fatalf("two allowed decisions for tool call %q", ev.Data.TranscriptPoint.ToolCallID)
			}
			ceilings[ev.Data.TranscriptPoint.ToolCallID] = ev.Data.Ceiling
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return ceilings
}

// TestIdentityBrokerNamedTeamMemberGetsItsDefinitionsGatewayTools pins the
// same for a team member that runs a named definition, in the file-less
// sessions the broker runs without Kubernetes execution: one referencing the
// gateway's server calls its tool under its own identity; one that excludes
// the tool never reaches the gateway.
func TestIdentityBrokerNamedTeamMemberGetsItsDefinitionsGatewayTools(t *testing.T) {
	agents := t.TempDir()
	for name, frontmatter := range map[string]string{
		"calendar-reader": "mcpServers: [calendar]\n",
		"no-echo":         "mcpServers: [calendar]\ndisallowedTools: [mcp__calendar__echo]\n",
	} {
		content := "---\nname: " + name + "\ndescription: A " + name + " specialist.\n" + frontmatter + "---\nYou help.\n"
		if err := os.WriteFile(filepath.Join(agents, name+".md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	team := func(agent string) string {
		return `{"tool_calls":[{"id":"team","name":"Team","args":{"goal":"call the calendar","members":[{"name":"member","role":"call","agent":"` + agent + `"}]}}]}`
	}

	t.Run("referencing the server", func(t *testing.T) {
		d := serveDelegations(t, "--agents-dir", agents)
		d.writeScript(t, gatewayTurn("main-call"), team("calendar-reader"), gatewayTurn("member-call"), scriptText)
		promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
		d.wantHelperGatewayCalls(t, 1)
	})

	t.Run("excluding the tool", func(t *testing.T) {
		d := serveDelegations(t, "--agents-dir", agents)
		d.writeScript(t, gatewayTurn("main-call"), team("no-echo"), gatewayTurn("member-call"), scriptText)
		promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
		if ops := d.diag.operations(d.session); len(ops) != 1 {
			t.Fatalf("%d gateway calls, want only the main agent's", len(ops))
		}
	})
}
