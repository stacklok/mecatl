package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/identitybroker"
	brokerlineage "github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

// TestAnAPITeamMemberRecordsAStandInParent is #2986's slice test through the
// real wiring and the real audit sink: a member of a team created over the
// API from a session registers with the session's main agent as its parent
// and has its run delegated from the RunTeam run, and both records in the
// audit file mark the main agent and its run as standing in for the API
// request. The main agent's own registration carries no such mark.
func TestAnAPITeamMemberRecordsAStandInParent(t *testing.T) {
	filler := make([]mockllm.Turn, 0, 20)
	for range 20 {
		filler = append(filler, mockllm.TextTurn("ok"))
	}
	auditFile := filepath.Join(t.TempDir(), "audit.jsonl")
	// API-created teams need a filesystem placement, and the broker refuses
	// a local workspace, so the session runs on a remote execution placement,
	// as with Kubernetes execution.
	ref := session.EnvironmentRef{Kind: "kubernetes", ID: "env-team", Revision: "rev-1"}
	env := tool.MustEnvironment(ref, memfs.NewWorkspace("/workspace"), memledger.New(), remotePermissionRunner{memfs.NewCommandRunner(), "/workspace"})
	built, err := buildIsolated(t, t.Context(), Config{
		PlacementProvider: remoteFactoryPlacement{env: env}, PlacementScope: "remote", RemoteExecution: true, Shell: "",
		MockProvider: mockllm.New(filler...), NoSoul: true, EnableTeams: true, SchedulerEnabled: false,
		IdentityBroker: true, IdentityBrokerConfigFile: testBrokerConfigFile(t), IdentityBrokerAuditFile: auditFile,
		AllowAllTools: true, GuardrailsDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(built.Close)
	ctx := session.WithPrincipal(t.Context(), &session.Principal{Issuer: "https://login.example.com", Subject: "alice-204", GrantType: session.GrantTypeUser})
	root, err := built.Service.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := built.Service.StartRun(ctx, root.ID, "hello")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	drainRun(run)
	built.Service.FinishRun(root.ID, run)

	teamID, roster, err := built.Service.CreateTeamForSession(ctx, root.ID, "api-team", "look", 0,
		[]agent.MemberSpec{{Name: "lead", Lead: true, InitialPrompt: "look"}})
	if err != nil {
		t.Fatalf("CreateTeamForSession: %v", err)
	}
	if _, err := built.Service.RunTeam(ctx, teamID, nil); err != nil {
		t.Fatalf("RunTeam: %v", err)
	}
	if len(roster) != 1 {
		t.Fatalf("roster = %+v, want one member", roster)
	}

	lineage := func(ev auditEvent) map[string]any {
		l, _ := ev.data()["lineage"].(map[string]any)
		return l
	}
	var mainReg, memberReg auditEvent
	for _, ev := range readAudit(t, auditFile, identitybroker.TypeInstanceRegistered) {
		if ev.str("outcome") != "success" {
			continue
		}
		switch lineage(ev)["host_session_id"] {
		case string(root.ID):
			mainReg = ev
		default:
			if lineage(ev)["parent_host_session_id"] == string(root.ID) {
				memberReg = ev
			}
		}
	}
	if mainReg == nil || memberReg == nil {
		t.Fatalf("registrations main %v member %v, want both", mainReg, memberReg)
	}
	if got, ok := lineage(mainReg)["stand_in_parent"]; !ok || got != false {
		t.Fatalf("main registration stand_in_parent = %v (present %t), want false", got, ok)
	}
	ml := lineage(memberReg)
	if ml["stand_in_parent"] != true || ml["parent_record"] != mainReg.str("audit_id") ||
		ml["parent_spiffe_id"] != mainReg.subject(identitybroker.SubjectAgentSPIFFEID) || ml["provenance"] != "reported:mecak8s" {
		t.Fatalf("member registration lineage = %v, want the main agent (%s) as a stand-in parent", ml, mainReg.str("audit_id"))
	}

	var delegations []auditEvent
	for _, ev := range readAudit(t, auditFile, identitybroker.TypeDelegation) {
		if ev.str("outcome") == "success" {
			delegations = append(delegations, ev)
		}
	}
	if len(delegations) != 1 {
		t.Fatalf("successful delegation records = %v, want the member's one", delegations)
	}
	dl := lineage(delegations[0])
	delegating, _ := dl["delegating"].(map[string]any)
	receiving, _ := dl["receiving"].(map[string]any)
	if dl["stand_in_delegating_run"] != true || delegating["registration_record"] != mainReg.str("audit_id") ||
		receiving["registration_record"] != memberReg.str("audit_id") || dl["delegating_run_recorded"] != true {
		t.Fatalf("member delegation lineage = %v, want the RunTeam run of the main agent marked as a stand-in", dl)
	}

	// The lineage walk ends at the marks: the delegation chain at the user
	// who ran the team, the creation ancestry at the member (#2844).
	raw, err := os.ReadFile(auditFile)
	if err != nil {
		t.Fatal(err)
	}
	x := brokerlineage.NewIndex()
	if err := x.Read(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	trail, err := x.Trace(brokerlineage.Start{Record: delegations[0].str("audit_id")})
	if err != nil {
		t.Fatalf("Trace: %v", err)
	}
	d, c := trail.Delegation, trail.Creation
	if !trail.Complete || d.End != brokerlineage.EndStandIn || d.RunOwner == nil || d.RunOwner.ID != "alice-204" ||
		d.RunOwner.Issuer != "https://login.example.com" || len(d.Links) != 1 {
		t.Fatalf("trail %+v, delegation chain %+v; want it to end at run owner alice-204", trail, d)
	}
	if c.End != brokerlineage.EndStandIn || len(c.Links) != 1 || c.Links[0].Record != memberReg.str("audit_id") || trail.Disagreements != nil {
		t.Fatalf("creation ancestry %+v, disagreements %+v; want the member alone, ending at its mark", c, trail.Disagreements)
	}
	if trail.Session == nil || trail.Session.Stop != nil || trail.Session.Owner == nil || trail.Session.Owner.ID != "alice-204" ||
		trail.Session.Owner.Issuer != "https://login.example.com" {
		t.Fatalf("session = %+v, want alice-204's", trail.Session)
	}
}
