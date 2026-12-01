package mcpbroker

import (
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

const gatewayEnrollmentTestLink = "https://gateway.example/v1/mcp/connect"

// gatewayEnrollment is an attachment whose only protected backend, "second",
// is a gateway route listed by list with tokens auth issues, on a clock the
// test moves.
type gatewayEnrollment struct {
	attachment *Attachment
	auth       *fakeAuthorizer
	mu         sync.Mutex
	now        time.Time
	listings   int
}

func newGatewayEnrollment(t *testing.T, auth *fakeAuthorizer) *gatewayEnrollment {
	t.Helper()
	f := &gatewayEnrollment{auth: auth, now: time.Unix(1_700_000_000, 0)}
	runtime := testAnonymousRuntime(t)
	runtime.oauth.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}
	testCatalogueProcess(runtime, &orderedCapabilityQueries{}, nil, "second")
	WithGatewayCalls(testGateway{endpoint: "https://gateway.example/mcp", resource: "https://gateway.example/mcp", client: &http.Client{},
		list: func(string, identitybroker.Token) ([]GatewayTool, error) {
			f.mu.Lock()
			f.listings++
			f.mu.Unlock()
			return []GatewayTool{{Name: "two", InputSchema: objectSchema()}}, nil
		}},
		GatewayCalls{Authorizer: auth, Reporter: auth, Credentials: gatewayListingCredentials(), Servers: []string{"second"}, ListingInterval: 15 * time.Second})(runtime)
	runtime.enableConnect(gatewayEnrollmentTestLink, &oauthRoute{})
	f.attachment = testAttachment(t, runtime)
	return f
}

func (f *gatewayEnrollment) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *gatewayEnrollment) listed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listings
}

func (f *gatewayEnrollment) begin(t *testing.T) contract.WorkspaceEnrollmentPresentation {
	t.Helper()
	presentation, err := f.attachment.BeginWorkspaceEnrollment(agentcredential.WithRun(t.Context(), gatewayListingTestRun))
	if err != nil {
		t.Fatalf("BeginWorkspaceEnrollment: %v", err)
	}
	return presentation
}

func (f *gatewayEnrollment) observe(t *testing.T, ref contract.WorkspaceEnrollmentRef) contract.WorkspaceEnrollmentResult {
	t.Helper()
	result, err := f.attachment.ObserveWorkspaceEnrollment(t.Context(), ref)
	if err != nil {
		t.Fatalf("ObserveWorkspaceEnrollment: %v", err)
	}
	return result
}

// TestGatewayEnrollmentListsWithTheIdentityBroker: an enrollment of gateway
// routes asks for no OAuth sign-in. It presents the connect link and asks to
// be observed at once; a user the gateway does not know stays pending, listed
// again no sooner than the interval, and once known gets the catalogue.
func TestGatewayEnrollmentListsWithTheIdentityBroker(t *testing.T) {
	subjectUnknown := identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, "")
	f := newGatewayEnrollment(t, &fakeAuthorizer{tokenPrefix: "listing-token-", script: []error{subjectUnknown}})
	presentation := f.begin(t)
	if presentation.URL != gatewayEnrollmentTestLink || !presentation.ObserveNow || !presentation.Valid() {
		t.Fatalf("presentation = %+v, want the connect link, observed at once", presentation)
	}
	f.attachment.runtime.stateMu.Lock()
	states := len(f.attachment.runtime.states)
	f.attachment.runtime.stateMu.Unlock()
	if states != 0 {
		t.Fatalf("the enrollment registered %d OAuth callback states, want none", states)
	}
	// Beginning again presents the same enrollment.
	if again := f.begin(t); again.Ref != presentation.Ref || again.URL != gatewayEnrollmentTestLink {
		t.Fatalf("a second begin = %+v, want %+v", again, presentation)
	}

	// The user is unknown at the gateway: pending, with nothing listed.
	if got := f.observe(t, presentation.Ref); got.Status != contract.WorkspaceEnrollmentPending {
		t.Fatalf("observe with an unknown user = %+v, want pending", got)
	}
	// Within the interval, no listing is asked for.
	f.advance(10 * time.Second)
	if got := f.observe(t, presentation.Ref); got.Status != contract.WorkspaceEnrollmentPending {
		t.Fatalf("observe within the interval = %+v, want pending", got)
	}
	if n := len(f.auth.calls()); n != 1 {
		t.Fatalf("AuthorizeCall requests = %d, want 1: none within the interval", n)
	}
	// After it, the listing runs again and succeeds.
	f.advance(5 * time.Second)
	got := f.observe(t, presentation.Ref)
	if got.Status != contract.WorkspaceEnrollmentConnected || got.Catalogue == nil {
		t.Fatalf("observe once known = %+v, want connected with a catalogue", got)
	}
	if names := got.Catalogue.ToolNames(); !slices.Contains(names, "mcp__second__two") {
		t.Fatalf("catalogue = %v, want the gateway's tool", names)
	}
	calls := f.auth.calls()
	if len(calls) != 2 || f.listed() != 1 {
		t.Fatalf("AuthorizeCall requests = %d, listings = %d; want 2 and 1", len(calls), f.listed())
	}
	for _, c := range calls {
		if c.Method != identitybroker.MethodToolsList || c.Server != "second" || c.RunID != gatewayListingTestRun.ID {
			t.Fatalf("request = %+v, want a listing of second in the enrollment's run", c)
		}
	}
	if calls[0].OperationID == calls[1].OperationID {
		t.Fatalf("both listings named operation %q, want one each", calls[0].OperationID)
	}
}

// TestGatewayEnrollmentFailsOnOtherRefusals: a refusal other than an
// unknown user fails the enrollment, and nothing is published.
func TestGatewayEnrollmentFailsOnOtherRefusals(t *testing.T) {
	for name, refusal := range map[string]error{
		"no grant":    identitybroker.ReasonError(identitybroker.ReasonNoGrant, ""),
		"unavailable": identitybroker.NewError(identitybroker.CodeUnavailable, "", "down"),
		"denied":      identitybroker.NewError(identitybroker.CodePermissionDenied, "", "ceiling"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newGatewayEnrollment(t, &fakeAuthorizer{script: []error{refusal}})
			presentation := f.begin(t)
			if got := f.observe(t, presentation.Ref); got.Status != contract.WorkspaceEnrollmentFailed || got.Catalogue != nil {
				t.Fatalf("observe = %+v, want failed", got)
			}
			if f.listed() != 0 {
				t.Fatal("a refused listing reached the gateway")
			}
		})
	}
}

// TestGatewayEnrollmentNeedsARunAndAConnectLink: without the main agent's
// run, or without the connect link, a gateway enrollment does not begin.
func TestGatewayEnrollmentNeedsARunAndAConnectLink(t *testing.T) {
	f := newGatewayEnrollment(t, &fakeAuthorizer{})
	if _, err := f.attachment.BeginWorkspaceEnrollment(t.Context()); err == nil {
		t.Fatal("began without a run")
	}
	f.attachment.runtime.connect = nil
	if _, err := f.attachment.BeginWorkspaceEnrollment(agentcredential.WithRun(t.Context(), gatewayListingTestRun)); err == nil {
		t.Fatal("began without the connect link")
	}
	if len(f.auth.calls()) != 0 {
		t.Fatal("a refused begin asked for a listing")
	}
}
