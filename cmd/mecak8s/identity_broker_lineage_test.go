package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// traceLineage runs `mecak8s lineage` with args over the audit files and
// returns its trail.
func traceLineage(t *testing.T, auditFiles []string, args ...string) lineage.Trail {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := runLineage(append(args, auditFiles...), strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("mecak8s lineage %v exited %d: %s", args, code, stderr.String())
	}
	var trail lineage.Trail
	if err := json.Unmarshal(stdout.Bytes(), &trail); err != nil {
		t.Fatalf("mecak8s lineage wrote %q: %v", stdout.String(), err)
	}
	return trail
}

// TestIdentityBrokerLineageFromAHelpersGatewayEvent is #2844's slice test:
// main calls the gateway, delegates to a subagent, and the subagent calls
// it. From the subagent's gateway event alone, `mecak8s lineage` finds the
// subagent, main that created it, the run main delegated from, the session,
// and Alice, from the audit files: the broker's, and the gateway's own.
func TestIdentityBrokerLineageFromAHelpersGatewayEvent(t *testing.T) {
	d := serveDelegations(t)
	d.writeScript(t, gatewayTurn("main-call"),
		`{"tool_calls":[{"id":"delegate","name":"Subagent","args":{"prompt":"call the calendar"}}]}`,
		gatewayTurn("child-call"), scriptText, scriptText)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	d.wantHelperGatewayCalls(t, 1)
	// Close sends the records still queued.
	d.built.Close()

	files := []string{d.auditFile, gatewayAuditFile(d.auditFile)}
	var events []auditLine
	for _, file := range files {
		events = append(events, readAuditFile(t, file)...)
	}
	tokens := map[string]string{} // decision AuditID to its gateway token jti
	for _, ev := range events {
		if ev.Type == identitybroker.TypeToolDecision {
			tokens[ev.AuditID] = ev.Data.GatewayToken.ID
		}
	}
	var helper, main []lineage.Trail
	for _, ev := range events {
		if ev.Component != "vmcp-server" || ev.Type != "mcp_tool_call" {
			continue
		}
		trail := traceLineage(t, files, "--record", ev.AuditID)
		if !trail.Complete || trail.Decision == "" {
			t.Fatalf("trail from gateway event %s = %+v, want a complete one through its decision", ev.AuditID, trail)
		}
		// The walk joined the decision that issued this event's token.
		if jti := ev.Subjects["gateway_token_jti"]; jti == "" || tokens[trail.Decision] != jti {
			t.Fatalf("gateway event %s with token %q joined decision %s with token %q", ev.AuditID, jti, trail.Decision, tokens[trail.Decision])
		}
		switch len(trail.Creation.Links) {
		case 1:
			main = append(main, trail)
		case 2:
			helper = append(helper, trail)
		default:
			t.Fatalf("trail from gateway event %s has creation ancestry %+v, want main or its subagent", ev.AuditID, trail.Creation)
		}
	}
	if len(helper) != 1 || len(main) != 1 {
		t.Fatalf("%d helper and %d main gateway trails, want one of each", len(helper), len(main))
	}
	h, m := helper[0], main[0]

	// Creation: the subagent, then main, which is the root.
	mainAgent := m.Creation.Links[0].Agent
	if c := h.Creation; c.End != lineage.EndRoot || c.Links[1].Agent != mainAgent || c.Links[0].Agent == mainAgent || c.Links[0].StandIn {
		t.Fatalf("subagent's creation ancestry = %+v, want the subagent under main %s", c, mainAgent)
	}
	// Delegation: one delegation from main's root run, the run main called
	// in, to the subagent's run.
	dl := h.Delegation
	if dl.End != lineage.EndRoot || len(dl.Links) != 1 || dl.Links[0].DelegatingAgent != mainAgent ||
		dl.RootRun != m.Delegation.RootRun || dl.Run == dl.RootRun || dl.Links[0].Provenance != identitybroker.ProvenanceReportedByMecak8s {
		t.Fatalf("subagent's delegation chain = %+v, main's root run %q; want one delegation from main's run", dl, m.Delegation.RootRun)
	}
	// Session: the same one, and Alice, whom AS-1 verified: her company
	// identity at the IdP, and her user at AS-1.
	s := h.Session
	if s.Record != m.Session.Record || s.UserRecord == "" || s.UserRecord != m.Session.UserRecord ||
		s.Owner == nil || s.Owner.ID != identityharness.Alice || s.Owner.Issuer != d.h.IdP.Issuer() || s.Owner.Provenance != identitybroker.ProvenanceVerified ||
		s.User == nil || s.User.ID == "" || s.User.Issuer != d.as1Server.Issuer() || s.User.Provenance != identitybroker.ProvenanceVerified {
		t.Fatalf("subagent's session = %+v (owner %+v, user %+v), want main's, Alice's from %s, with a user AS-1 %s verified",
			s, s.Owner, s.User, d.h.IdP.Issuer(), d.as1Server.Issuer())
	}

	// act.sub alone leads to the subagent's creation ancestry, not to a
	// session or run.
	byAgent := traceLineage(t, files, "--agent", h.Creation.Links[0].Agent)
	if byAgent.Complete || byAgent.Session.Stop == nil || byAgent.Delegation.Stop == nil || len(byAgent.Creation.Links) != 2 ||
		byAgent.Creation.End != lineage.EndRoot {
		t.Fatalf("trail by agent = %+v, want the creation ancestry, and the session and run unresolved", byAgent)
	}
}

func TestLineageUsage(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.log")
	for _, tc := range []struct {
		args []string
		code int
	}{
		{nil, 2},
		{[]string{"--record", "a", "--agent", "b"}, 2},
		{[]string{"--bogus"}, 2},
		{[]string{"--help"}, 0},
		{[]string{"--record", "rec_missing"}, 1},
		{[]string{"--record", "rec_missing", missing}, 1},
	} {
		var stdout, stderr bytes.Buffer
		if code := runLineage(tc.args, strings.NewReader("{}\n"), &stdout, &stderr); code != tc.code {
			t.Errorf("mecak8s lineage %v exited %d, want %d: %s", tc.args, code, tc.code, stderr.String())
		}
	}
	// A read error names standard input as its source.
	var stdout, stderr bytes.Buffer
	if code := runLineage([]string{"--record", "rec_1"}, strings.NewReader(strings.Repeat("x", 17<<20)), &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "standard input: line 1") {
		t.Errorf("mecak8s lineage over an overlong line on standard input exited %d: %s; want 1, naming standard input", code, stderr.String())
	}
}
