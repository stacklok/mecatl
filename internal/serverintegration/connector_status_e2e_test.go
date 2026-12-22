package serverintegration

import (
	"reflect"
	"testing"

	"github.com/stacklok/mecatl/engine/session"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

func inspectMultiUpstream(t *testing.T, f *multiUpstreamFixture, enrollment brokercontract.EnrollmentState, catalogue brokercontract.CatalogueState) {
	t.Helper()
	ctx := session.WithPrincipal(t.Context(), connectorOwner())
	saves, attaches := f.sessions.saves.Load(), f.brokers.attaches.Load()
	before, err := f.sessions.Load(ctx, f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	headersA, callsA := f.mcpA.snapshot()
	headersB, callsB := f.mcpB.snapshot()
	f.issuerA.mu.Lock()
	tokensA, refreshA := f.issuerA.initialTokens, f.issuerA.refreshes
	f.issuerA.mu.Unlock()
	f.issuerB.mu.Lock()
	tokensB, refreshB := f.issuerB.initialTokens, f.issuerB.refreshes
	f.issuerB.mu.Unlock()
	f.mu.Lock()
	builds := len(f.catalogueBuilds)
	f.mu.Unlock()
	for range 3 {
		inventory, err := f.service.ListSessionMcpConnectors(ctx, f.session.ID)
		if err != nil {
			t.Fatal(err)
		}
		if inventory.Availability != "available" || inventory.EnrollmentState != enrollment || len(inventory.Connectors) != 2 {
			t.Fatalf("inventory: %+v", inventory)
		}
		for _, row := range inventory.Connectors {
			wantCount := uint32(0)
			if catalogue == "discovered" {
				wantCount = 1
			}
			if row.CatalogueState != catalogue || row.ToolCount != wantCount {
				t.Fatalf("row: %+v", row)
			}
		}
	}
	after, err := f.sessions.Load(ctx, f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f.brokers.attaches.Load() != attaches {
		t.Fatal("inspection attached or created broker state")
	}
	if f.sessions.saves.Load() != saves || !reflect.DeepEqual(before, after) {
		t.Fatal("inspection changed persisted session")
	}
	gotA, gotCallsA := f.mcpA.snapshot()
	gotB, gotCallsB := f.mcpB.snapshot()
	if !reflect.DeepEqual(headersA, gotA) || !reflect.DeepEqual(headersB, gotB) || callsA != gotCallsA || callsB != gotCallsB {
		t.Fatal("inspection contacted an upstream")
	}
	f.issuerA.mu.Lock()
	defer f.issuerA.mu.Unlock()
	f.issuerB.mu.Lock()
	defer f.issuerB.mu.Unlock()
	if tokensA != f.issuerA.initialTokens || refreshA != f.issuerA.refreshes || tokensB != f.issuerB.initialTokens || refreshB != f.issuerB.refreshes {
		t.Fatal("inspection changed credentials")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if builds != len(f.catalogueBuilds) {
		t.Fatal("inspection rebuilt engine")
	}
}

func TestBrokerMCPStatus_Scenario1_ReadOnly(t *testing.T) {
	for _, phase := range []string{"before consent", "after consent", "published"} {
		t.Run(phase, func(t *testing.T) {
			f := newMultiUpstreamFixture(t, false, session.WithPrincipal(t.Context(), connectorOwner()))
			started := f.start()
			if phase != "before consent" && f.drive(started.URL) != 200 {
				t.Fatal("consent failed")
			}
			enrollment, catalogue := brokercontract.EnrollmentPending, brokercontract.CatalogueHidden
			if phase == "published" {
				f.connect()
				enrollment, catalogue = brokercontract.EnrollmentCompleted, brokercontract.CatalogueDiscovered
			}
			inspectMultiUpstream(t, f, enrollment, catalogue)
		})
	}
}

func TestBrokerMCPStatus_Scenario1_PersistedPendingGate(t *testing.T) {
	ctx := session.WithPrincipal(t.Context(), connectorOwner())
	f := newMultiUpstreamFixture(t, false, ctx)
	started := f.start()

	// Terminate the broker-owned transaction without calling the service's
	// settlement path. The aggregate's pending prompt gate must remain intact.
	attachment, _, err := f.process.Runtime.AttachSession(ctx, f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := attachment.CancelWorkspaceEnrollment(ctx, started.Ref)
	if err != nil || cancelled.Status != brokercontract.WorkspaceEnrollmentCancelled {
		t.Fatalf("cancelled terminal broker attempt = %#v, %v", cancelled, err)
	}

	saves := f.sessions.saves.Load()
	inventory, err := f.service.ListSessionMcpConnectors(ctx, f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inventory.EnrollmentState != "not_started" {
		t.Fatalf("enrollment state = %q, want no active broker enrollment", inventory.EnrollmentState)
	}
	after, err := f.sessions.Load(ctx, f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := after.PendingWorkspaceEnrollment(); !ok || string(got.ID) != string(started.Ref.ID) {
		t.Fatalf("persisted pending gate = %+v, %v; want enrollment %q", got, ok, started.Ref.ID)
	}
	if got := f.sessions.saves.Load() - saves; got != 0 {
		t.Fatalf("inspection saved or settled persisted enrollment %d times", got)
	}
}

func TestBrokerMCPStatus_Scenario1_PublicationBeforeSessionCommit(t *testing.T) {
	for _, failure := range []string{"engine rebuild", "aggregate save"} {
		t.Run(failure, func(t *testing.T) {
			f := newMultiUpstreamFixture(t, false, session.WithPrincipal(t.Context(), connectorOwner()))
			started := f.start()
			if f.drive(started.URL) != 200 {
				t.Fatal("consent failed")
			}
			if failure == "engine rebuild" {
				f.failBuilds = 1
			} else {
				f.sessions.failSaves.Store(true)
			}
			if _, err := f.service.ConnectWorkspaceServices(f.ctx, f.session.ID); err == nil {
				t.Fatal("injected failure did not fire")
			}
			pending, err := f.sessions.Load(t.Context(), f.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := pending.PendingWorkspaceEnrollment(); !ok {
				t.Fatal("failed publication cleared persisted pending gate")
			}
			inspectMultiUpstream(t, f, "completed", "discovered")
		})
	}
}
