package main

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/mockscript"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// The tests in this file run each kind of helper agent's gateway call
// through mecak8s's startup, the real AS-1 and AS-2, and the embedded vMCP,
// with the identity broker's run, owner and delegation checks on (#2557). A
// helper is not a root instance, so the broker refuses its call unless
// mecak8s reported the delegation that started its run: a completed call by
// a helper proves the report reached the broker and was accepted. Each
// script's first turn is a gateway call by the main agent, made before any
// helper exists, so the first ID-JAG names the main agent. Their stand-ins
// are listed on TestIdentityBrokerGatewayCallAgainstRealAS1.

// lateScript is a mock model that loads its script at its first turn, so a
// test can write a script naming the session it created.
type lateScript struct {
	load func() (port.LLMProvider, error)
}

func newLateScript(path string) *lateScript {
	return &lateScript{load: sync.OnceValues(func() (port.LLMProvider, error) { return mockscript.Load(path) })}
}

func (*lateScript) Capabilities() port.ProviderCapabilities { return port.ProviderCapabilities{} }

func (l *lateScript) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	inner, err := l.load()
	if err != nil {
		return nil, err
	}
	return inner.Stream(ctx, req)
}

// delegationServe is mecak8s serving the gateway with teams on, one session
// Alice created, and the mock model's script file.
type delegationServe struct {
	*gatewayServe
	diag    *gatewayCallDiagnostics
	script  string
	session string
}

// serveDelegations serves mecak8s with teams on and extraArgs as further
// flags.
func serveDelegations(t *testing.T, extraArgs ...string) *delegationServe {
	t.Helper()
	return serveDelegationsWith(t, append([]string{"--enable-teams"}, extraArgs...)...)
}

// serveDelegationsWith serves mecak8s with args as its only further flags.
func serveDelegationsWith(t *testing.T, args ...string) *delegationServe {
	t.Helper()
	return serveDelegationsEditing(t, nil, args...)
}

// serveDelegationsEditing serves mecak8s with args as its only further
// flags, and edit, when set, changing its application configuration.
func serveDelegationsEditing(t *testing.T, edit func(*app.Config), args ...string) *delegationServe {
	t.Helper()
	d := &delegationServe{diag: &gatewayCallDiagnostics{}, script: filepath.Join(t.TempDir(), "script.json")}
	model := newLateScript(d.script)
	// No workspace: the broker refuses one on this process's filesystem, so
	// parallel branches and API-created teams, which need one, run only with
	// Kubernetes execution, which this suite cannot start. They report their
	// delegations through the same RegisterHelper path these tests drive.
	d.gatewayServe = serveConnectedGatewayIdentityBroker(t, "",
		args,
		func(cfg *app.Config) {
			cfg.MockProvider = model
			cfg.Diagnostics = d.diag
			if edit != nil {
				edit(cfg)
			}
		})
	d.session = createSession(t, d.api, d.alice)
	return d
}

// writeScript writes the mock model's turns, each SESSION replaced by the
// session's ID, followed by text turns for whichever agent asks next.
func (d *delegationServe) writeScript(t *testing.T, turns ...string) {
	t.Helper()
	turns = append(turns, slices.Repeat([]string{scriptText}, 40)...)
	doc := `{"turns":[` + strings.ReplaceAll(strings.Join(turns, ","), "SESSION", d.session) + `]}`
	if err := os.WriteFile(d.script, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

const scriptText = `{"text":"done"}`

// gatewayTurn is a mock model turn calling the gateway route's tool.
func gatewayTurn(id string) string {
	return fmt.Sprintf(`{"tool_calls":[{"id":%q,"name":"mcp__calendar__echo","args":{"a":1}}]}`, id)
}

// wantHelperGatewayCalls fails t unless every gateway call completed with an
// ID-JAG, the calendar backend running it with Alice's provider token, the
// first naming the main agent, and at least minHelperCalls named another
// agent.
func (d *delegationServe) wantHelperGatewayCalls(t *testing.T, minHelperCalls int) {
	t.Helper()
	ops := d.diag.operations(d.session)
	for _, op := range ops {
		d.wantCompletedCall(t, op, d.diag.call(op))
	}
	d.wantCalendarRan(t, len(ops))
	issued := d.idjags(t)
	if len(issued) != len(ops) || len(issued) == 0 {
		t.Fatalf("AS-1 issued %d ID-JAGs for %d gateway calls", len(issued), len(ops))
	}
	actor := func(i int) any { return issued[i]["act"].(map[string]any)["sub"] }
	helperCalls := 0
	for i := range issued {
		if actor(i) != actor(0) {
			helperCalls++
		}
		if issued[i]["sub"] != issued[0]["sub"] {
			t.Errorf("ID-JAG %d acts for %v, ID-JAG 1 for %v; all act for Alice", i+1, issued[i]["sub"], issued[0]["sub"])
		}
	}
	if helperCalls < minHelperCalls {
		t.Fatalf("%d of %d gateway calls were by a helper, want at least %d", helperCalls, len(issued), minHelperCalls)
	}
}

// TestIdentityBrokerTeamMemberGatewayCall pins that a member of a team the
// Team tool starts makes gateway calls under its reported delegation. The
// members are generic, so each gets every gateway tool; they share the mock
// script, so which calls first varies.
func TestIdentityBrokerTeamMemberGatewayCall(t *testing.T) {
	d := serveDelegations(t)
	d.writeScript(t, gatewayTurn("main-call"),
		`{"tool_calls":[{"id":"team","name":"Team","args":{"goal":"call the calendar","members":[{"name":"lead","role":"lead"},{"name":"rev","role":"review"}]}}]}`,
		gatewayTurn("member-call-1"), scriptText, gatewayTurn("member-call-2"), scriptText)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	d.wantHelperGatewayCalls(t, 1)
}

// TestIdentityBrokerResumedHelperGatewayCallAfterReopen pins that a subagent
// resumed after its root's broker session closed is delegated again from the
// resuming run in the reopened broker session, so its gateway call passes.
func TestIdentityBrokerResumedHelperGatewayCallAfterReopen(t *testing.T) {
	d := serveDelegations(t)
	d.writeScript(t, gatewayTurn("main-call"),
		`{"tool_calls":[{"id":"delegate","name":"Subagent","args":{"prompt":"call the calendar"}}]}`,
		gatewayTurn("child-call"), scriptText, scriptText,
		`{"tool_calls":[{"id":"resume","name":"Subagent","args":{"resume":"subagent-SESSION-delegate","prompt":"call it again"}}]}`,
		gatewayTurn("resumed-call"), scriptText)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	opened, ok, err := d.built.IdentityBroker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: d.session})
	if err != nil || !ok {
		t.Fatalf("FindSession = %v, %v; want the session's broker session", ok, err)
	}
	if err := d.built.IdentityBroker.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: opened.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
		t.Fatalf("close the broker session: %v", err)
	}
	// AS-1 converts an access token at one session open, so Alice signs in
	// again, as mecatui gets a fresh token for each.
	fresh := d.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value()
	promptApprovingAsks(t, d.api, fresh, d.session, "resume it", nil)
	reopened, ok, err := d.built.IdentityBroker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: d.session})
	if err != nil || !ok || reopened.ID == opened.ID {
		t.Fatalf("after the resume, broker session = %+v, %v, %v; want a new one", reopened, ok, err)
	}
	d.wantHelperGatewayCalls(t, 2)
	// Both helper calls are the one subagent's.
	issued := d.idjags(t)
	if child, resumed := issued[1]["act"], issued[2]["act"]; fmt.Sprint(child) != fmt.Sprint(resumed) {
		t.Fatalf("the resumed subagent called as %v, before the reopen as %v; want the same agent", resumed, child)
	}
}

// TestIdentityBrokerRecordsWhoActed pins that a real run records who acted
// in the audit file, through the toolhive-core logger: the broker session's
// open, the registrations of the main agent and a subagent, the subagent's
// delegation, and each gateway call's ID-JAG and decision, as profile
// events; and the embedded gateway's own event of each call, naming the
// acting agent from the token's act as toolhive-core's delegation chain. No
// event carries a credential AS-1 issued or was sent, Alice's access token
// from the session open included.
func TestIdentityBrokerRecordsWhoActed(t *testing.T) {
	d := serveDelegations(t)
	d.writeScript(t, gatewayTurn("main-call"),
		`{"tool_calls":[{"id":"delegate","name":"Subagent","args":{"prompt":"call the calendar"}}]}`,
		gatewayTurn("child-call"), scriptText, scriptText)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	d.wantHelperGatewayCalls(t, 1)
	// Close sends the records still queued.
	d.built.Close()

	events := readAuditFile(t, d.auditFile)
	successes := map[string]int{}
	ids := map[string]bool{}
	registrations := map[string]auditLine{}
	for _, ev := range events {
		if ev.Component != "mecatl-broker" {
			continue
		}
		t.Logf("record %s %s %s", ev.Type, ev.AuditID, ev.Outcome)
		if ids[ev.AuditID] || !strings.HasPrefix(ev.AuditID, "rec_") {
			t.Fatalf("record %s %s repeats or lacks an AuditID", ev.Type, ev.AuditID)
		}
		ids[ev.AuditID] = true
		if ev.Outcome == "success" {
			successes[ev.Type]++
		}
		if ev.Type == identitybroker.TypeInstanceRegistered && ev.Outcome == "success" {
			registrations[ev.AuditID] = ev
		}
	}
	for typ, want := range map[string]int{
		identitybroker.TypeSessionOpen:        1,
		identitybroker.TypeInstanceRegistered: 2,
		identitybroker.TypeDelegation:         1,
		identitybroker.TypeIDJAG:              2,
		identitybroker.TypeToolDecision:       2,
	} {
		if successes[typ] < want {
			t.Errorf("%d successful %s records, want at least %d", successes[typ], typ, want)
		}
	}
	// The main agent's registration has no parent; the subagent's names the
	// main agent's by AuditID and SPIFFE ID, and each names its own ag_
	// identifier and the SPIFFE ID that ends in it.
	var root, child auditLine
	for _, reg := range registrations {
		if reg.Data.Lineage.ParentRecord == "" {
			root = reg
		} else {
			child = reg
		}
	}
	for _, reg := range []auditLine{root, child} {
		id := reg.Subjects[identitybroker.SubjectAgentActorID]
		if !strings.HasPrefix(id, "ag_") || !strings.HasSuffix(reg.Subjects[identitybroker.SubjectAgentSPIFFEID], "/agent/"+id) {
			t.Fatalf("registration %+v lacks its ag_ identifier or SPIFFE ID", reg)
		}
	}
	if child.Data.Lineage.ParentRecord != root.AuditID || child.Data.Lineage.Parent != root.Subjects[identitybroker.SubjectAgentSPIFFEID] {
		t.Fatalf("subagent registration names parent %q (%s), want the main agent's %q (%s)",
			child.Data.Lineage.ParentRecord, child.Data.Lineage.Parent, root.AuditID, root.Subjects[identitybroker.SubjectAgentSPIFFEID])
	}
	// The main agent created the subagent and its run delegated to it, so
	// neither record marks a stand-in, and each says so rather than leaving
	// the mark out. A member of a team created over the API, which this
	// suite cannot start without Kubernetes execution, is marked; see
	// internal/app's TestAnAPITeamMemberRecordsAStandInParent.
	if m := child.Data.Lineage.StandInParent; m == nil || *m {
		t.Fatalf("subagent registration stand_in_parent = %v, want false", m)
	}
	for _, ev := range events {
		if ev.Component == "mecatl-broker" && ev.Type == identitybroker.TypeDelegation && ev.Outcome == "success" {
			if m := ev.Data.Lineage.StandInDelegatingRun; m == nil || *m {
				t.Fatalf("subagent delegation %s stand_in_delegating_run = %v, want false", ev.AuditID, m)
			}
		}
	}

	// The gateway's events of the calls name the acting agent as
	// toolhive-core's delegation chain of the token's act.
	wantChains := map[string]bool{}
	for _, claims := range d.idjags(t) {
		wantChains[delegationChainJSON(t, claims["act"])] = true
	}
	gatewayCalls := 0
	for _, ev := range readAuditFile(t, gatewayAuditFile(d.auditFile)) {
		if ev.Component != "vmcp-server" || ev.Type != "mcp_tool_call" {
			continue
		}
		gatewayCalls++
		if !wantChains[string(ev.Delegation)] {
			t.Errorf("gateway event delegation %s, want one of the ID-JAGs' act chains %v", ev.Delegation, wantChains)
		}
	}
	if gatewayCalls < 2 {
		t.Fatalf("%d gateway tool-call events, want one per call", gatewayCalls)
	}

	raw, err := os.ReadFile(d.auditFile)
	if err != nil {
		t.Fatal(err)
	}
	gatewayRaw, err := os.ReadFile(gatewayAuditFile(d.auditFile))
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, gatewayRaw...)
	credentials := []string{d.alice}
	for _, r := range d.as1.Requests() {
		credentials = append(credentials, r.ClientAssertion, r.Assertion, r.ActorToken, r.IssuedToken)
	}
	for _, c := range credentials {
		if c != "" && strings.Contains(string(raw), c) {
			t.Fatal("an audit event carries a credential value")
		}
	}
	// The gateway tokens AS-2 issued and the refresh tokens are never seen
	// here, so look for any token by its shape. Positive control: Alice's
	// access token, a JWT, has that shape.
	if !credentialShape.MatchString(d.alice) {
		t.Fatal("the token-shape scan misses a JWT")
	}
	if m := credentialShape.FindString(string(raw)); m != "" {
		t.Fatalf("an audit event carries a token-shaped value starting %.12q", m)
	}
}

// TestIdentityBrokerGatewayEventsNameTheirDecision pins that each embedded
// gateway's tool-call event joins exactly one broker decision by the gateway
// token's jti and the call's operation ID (#3023), even when one agent makes
// two identical calls in one turn, whose events agree on user, agent, tool,
// and nearly on time. The echo tool is read-only, so the two calls may run
// in parallel; the checks hold in any order.
func TestIdentityBrokerGatewayEventsNameTheirDecision(t *testing.T) {
	d := serveDelegations(t)
	d.writeScript(t, `{"tool_calls":[`+
		`{"id":"call-a","name":"mcp__calendar__echo","args":{"a":1}},`+
		`{"id":"call-b","name":"mcp__calendar__echo","args":{"a":1}}]}`)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	d.wantHelperGatewayCalls(t, 0)
	ops := d.diag.operations(d.session)
	if len(ops) != 2 || ops[0] == ops[1] {
		t.Fatalf("gateway calls name operations %v, want two different ones", ops)
	}
	// Close sends the records still queued.
	d.built.Close()

	events := append(readAuditFile(t, d.auditFile), readAuditFile(t, gatewayAuditFile(d.auditFile))...)
	decisions := map[string]auditLine{} // by gateway token jti
	var gateway []auditLine
	for _, ev := range events {
		switch {
		case ev.Component == auditsink.Component && ev.Type == identitybroker.TypeToolDecision &&
			ev.Outcome == "success" && slices.Contains(ops, ev.extra(auditsink.ExtraOperationID)):
			if _, dup := decisions[ev.Data.GatewayToken.ID]; dup || ev.Data.GatewayToken.ID == "" {
				t.Fatalf("decision %s names gateway token %q, which is empty or repeats", ev.AuditID, ev.Data.GatewayToken.ID)
			}
			decisions[ev.Data.GatewayToken.ID] = ev
		case ev.Component == "vmcp-server" && ev.Type == "mcp_tool_call":
			gateway = append(gateway, ev)
		}
	}
	if len(decisions) != 2 || len(gateway) != 2 {
		t.Fatalf("%d successful decisions and %d gateway tool-call events, want two of each", len(decisions), len(gateway))
	}
	joined := map[string]bool{}
	for _, ev := range gateway {
		decision, ok := decisions[ev.Subjects["gateway_token_jti"]]
		if !ok {
			t.Fatalf("gateway event subjects %v name no decision's gateway token", ev.Subjects)
		}
		if joined[decision.AuditID] {
			t.Fatalf("both gateway events name decision %s", decision.AuditID)
		}
		joined[decision.AuditID] = true
		if got, want := ev.Subjects["operation_id"], decision.extra(auditsink.ExtraOperationID); got != want {
			t.Fatalf("gateway event with decision %s's token names operation %q, want %q", decision.AuditID, got, want)
		}
	}
}

// TestTheGatewayAuditFileIsUnaffectedByBrokerRotation pins that with the
// identity broker's audit file rotating at every record, the embedded
// gateway's events are each whole in its own file, which never rotates, and
// none reach the broker's files, which mecak8s's own records share.
func TestTheGatewayAuditFileIsUnaffectedByBrokerRotation(t *testing.T) {
	d := serveDelegationsEditing(t, func(cfg *app.Config) { cfg.IdentityBrokerAuditFileMaxBytes = 1 }, "--enable-teams")
	d.writeScript(t, `{"tool_calls":[`+
		`{"id":"call-a","name":"mcp__calendar__echo","args":{"a":1}},`+
		`{"id":"call-b","name":"mcp__calendar__echo","args":{"a":1}}]}`)
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	d.wantHelperGatewayCalls(t, 0)
	// Close sends the records still queued.
	d.built.Close()

	dir := filepath.Dir(d.auditFile)
	rotated, err := filepath.Glob(filepath.Join(dir, "audit-2[0-9][0-9][0-9]-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rotated) < 2 {
		t.Fatalf("%d rotated broker files, want the broker's file rotated at its records", len(rotated))
	}
	decisions := 0
	for _, file := range append(rotated, d.auditFile) {
		for _, ev := range readAuditFile(t, file) {
			if ev.Component == "vmcp-server" {
				t.Fatalf("%s holds a gateway event, want the gateway's in its own file", file)
			}
			if ev.Type == identitybroker.TypeToolDecision && ev.Outcome == "success" {
				decisions++
			}
		}
	}
	gatewayCalls := 0
	for _, ev := range readAuditFile(t, gatewayAuditFile(d.auditFile)) {
		if ev.Component == "vmcp-server" && ev.Type == "mcp_tool_call" {
			gatewayCalls++
		}
	}
	if decisions != 2 || gatewayCalls != 2 {
		t.Fatalf("%d decisions in the broker's files and %d gateway tool-call events in the gateway's, want two of each", decisions, gatewayCalls)
	}
	if siblings, _ := filepath.Glob(filepath.Join(dir, "audit-gateway-*")); len(siblings) != 0 {
		t.Fatalf("gateway file rotated: %v", siblings)
	}
}
