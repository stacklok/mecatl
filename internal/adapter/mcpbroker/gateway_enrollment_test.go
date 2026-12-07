package mcpbroker

import (
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

const gatewayEnrollmentTestLink = "https://gateway.example/v1/mcp/connect"

// gatewayEnrollment is an attachment whose protected backends, "second"
// unless servers are given, are gateway routes the test gateway lists, with
// tokens auth issues, on a clock the test moves.
type gatewayEnrollment struct {
	attachment *Attachment
	auth       *fakeAuthorizer
	mu         sync.Mutex
	now        time.Time
	listings   int
	// bearers are the tokens each listing was sent with, by server, in order.
	bearers map[string][]string
	// tools, when set, is what the gateway lists for server at the nth
	// listing, from 1; otherwise every server lists the tool "two".
	tools func(server string, n int) []GatewayTool
}

func newGatewayEnrollment(t *testing.T, auth *fakeAuthorizer, servers ...string) *gatewayEnrollment {
	t.Helper()
	if len(servers) == 0 {
		servers = []string{"second"}
	}
	f := &gatewayEnrollment{auth: auth, now: time.Unix(1_700_000_000, 0), bearers: map[string][]string{}}
	runtime := testAnonymousRuntime(t)
	runtime.oauth.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}
	testCatalogueProcess(runtime, &orderedCapabilityQueries{}, nil, servers...)
	WithGatewayCalls(testGateway{endpoint: "https://gateway.example/mcp", resource: "https://gateway.example/mcp", client: &http.Client{},
		list: func(server string, token identitybroker.Token) ([]GatewayTool, error) {
			f.mu.Lock()
			f.listings++
			f.bearers[server] = append(f.bearers[server], token.Value())
			n, tools := f.listings, f.tools
			f.mu.Unlock()
			if tools != nil {
				return tools(server, n), nil
			}
			return []GatewayTool{{Name: "two", InputSchema: objectSchema()}}, nil
		}},
		GatewayCalls{Authorizer: auth, Reporter: auth, Credentials: gatewayListingCredentials(), Servers: servers, ListingInterval: 15 * time.Second})(runtime)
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
	if again := f.begin(t); again.Ref != presentation.Ref || again.URL != gatewayEnrollmentTestLink || !again.ObserveNow {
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

// TestGatewayEnrollmentFreezesWithASignInRoute: a server whose provider the
// user has not connected lists only the gateway's sign-in tool, and the
// enrollment completes at once with that server's sign-in route beside the
// other server's tools. Once the provider is connected, enrolling again
// replaces the whole catalogue: the sign-in route gives way to the server's
// real tools.
func TestGatewayEnrollmentFreezesWithASignInRoute(t *testing.T) {
	f := newGatewayEnrollment(t, &fakeAuthorizer{tokenPrefix: "listing-token-"}, "second", "third")
	f.tools = func(server string, n int) []GatewayTool {
		// Third's provider is connected only after the first enrollment's
		// listings, 1 and 2.
		if server == "third" && n < 3 {
			return []GatewayTool{{Name: gatewaySignInTool, InputSchema: objectSchema(), SignIn: true}}
		}
		return []GatewayTool{{Name: "two", InputSchema: objectSchema()}}
	}
	got := f.observe(t, f.begin(t).Ref)
	if got.Status != contract.WorkspaceEnrollmentConnected || got.Catalogue == nil {
		t.Fatalf("observe with third not connected = %+v, want connected with a catalogue", got)
	}
	if names, want := got.Catalogue.ToolNames(), []string{"mcp__second__two", "mcp__third__sign_in"}; !containsAll(names, want) || slices.Contains(names, "mcp__third__two") {
		t.Fatalf("catalogue = %v, want %v and not third's real tool", names, want)
	}
	if r, ok := f.attachment.lookupRoute("mcp__third__sign_in"); !ok || !r.signIn {
		t.Fatalf("third's route = %+v, %v; want its sign-in route", r, ok)
	}

	if err := f.attachment.ResetWorkspaceEnrollment(t.Context()); err != nil {
		t.Fatal(err)
	}
	got = f.observe(t, f.begin(t).Ref)
	if got.Status != contract.WorkspaceEnrollmentConnected || got.Catalogue == nil {
		t.Fatalf("enrolling again = %+v, want connected", got)
	}
	if names := got.Catalogue.ToolNames(); !containsAll(names, []string{"mcp__second__two", "mcp__third__two"}) || slices.Contains(names, "mcp__third__sign_in") {
		t.Fatalf("catalogue after third connected = %v, want both servers' real tools and no sign-in route", names)
	}
	if _, ok := f.attachment.lookupRoute("mcp__third__sign_in"); ok {
		t.Fatal("the sign-in route survived the new catalogue")
	}
}

// containsAll reports whether names holds every name in want.
func containsAll(names, want []string) bool {
	for _, w := range want {
		if !slices.Contains(names, w) {
			return false
		}
	}
	return true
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

// TestGatewayEnrollmentListsEachServerWithAFreshToken: every listing of
// every server asks the identity broker for its own token, and none is kept:
// a listing refused for one server lists both again with new tokens, and a
// later enrollment asks again for each.
func TestGatewayEnrollmentListsEachServerWithAFreshToken(t *testing.T) {
	subjectUnknown := identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, "")
	// The first listing's second server is refused: the user is unknown.
	f := newGatewayEnrollment(t, &fakeAuthorizer{tokenPrefix: "listing-token-", script: []error{nil, subjectUnknown}}, "second", "third")
	first := f.begin(t)
	if got := f.observe(t, first.Ref); got.Status != contract.WorkspaceEnrollmentPending {
		t.Fatalf("observe with the third server refused = %+v, want pending", got)
	}
	f.advance(15 * time.Second)
	if got := f.observe(t, first.Ref); got.Status != contract.WorkspaceEnrollmentConnected {
		t.Fatalf("observe once known = %+v, want connected", got)
	}
	if err := f.attachment.ResetWorkspaceEnrollment(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.observe(t, f.begin(t).Ref); got.Status != contract.WorkspaceEnrollmentConnected {
		t.Fatalf("a later enrollment = %+v, want connected", got)
	}

	requests := f.auth.calls()
	if len(requests) != 6 {
		t.Fatalf("AuthorizeCall requests = %d, want 6: one per server per listing", len(requests))
	}
	ops := map[string]bool{}
	for _, r := range requests {
		ops[r.OperationID] = true
	}
	if len(ops) != len(requests) {
		t.Fatalf("listings shared operations: %d operations for %d requests", len(ops), len(requests))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// Token 2 was refused before it was issued, so no listing was sent with it.
	want := map[string][]string{
		"second": {"listing-token-1", "listing-token-3", "listing-token-5"},
		"third":  {"listing-token-4", "listing-token-6"},
	}
	if !reflect.DeepEqual(f.bearers, want) {
		t.Fatalf("listings were sent with %v, want %v", f.bearers, want)
	}
}

// TestCompletedWorkspaceCatalogueReportsWhatTheLogicalSessionHolds: a handle
// attached after an enrollment completed carries that frozen catalogue; a reset
// withdraws it, and a closed handle reports none.
func TestCompletedWorkspaceCatalogueReportsWhatTheLogicalSessionHolds(t *testing.T) {
	f := newGatewayEnrollment(t, &fakeAuthorizer{tokenPrefix: "listing-token-"})
	if _, ok := f.attachment.CompletedWorkspaceCatalogue(); ok {
		t.Fatal("a session that never enrolled reports a completed catalogue")
	}
	done := f.observe(t, f.begin(t).Ref)
	if done.Status != contract.WorkspaceEnrollmentConnected || done.Catalogue == nil {
		t.Fatalf("observe = %+v, want connected", done)
	}

	reattached, _, err := f.attachment.runtime.AttachSession(t.Context(), "session")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reattached.(*Attachment).CompletedWorkspaceCatalogue()
	if !ok || got.Ref() != done.Catalogue.Ref() || !slices.Equal(got.ToolNames(), done.Catalogue.ToolNames()) {
		t.Fatalf("reattached catalogue = %v, %v; want ref %+v and names %v", got, ok, done.Catalogue.Ref(), done.Catalogue.ToolNames())
	}

	if err := f.attachment.ResetWorkspaceEnrollment(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.attachment.CompletedWorkspaceCatalogue(); ok {
		t.Fatal("a reset session still reports a completed catalogue")
	}
	if _, ok := reattached.(*Attachment).CompletedWorkspaceCatalogue(); ok {
		t.Fatal("a handle of a reset logical session still reports a completed catalogue")
	}

	again := f.observe(t, f.begin(t).Ref)
	if again.Status != contract.WorkspaceEnrollmentConnected {
		t.Fatalf("enrolling again = %+v", again)
	}
	if _, ok := f.attachment.CompletedWorkspaceCatalogue(); !ok {
		t.Fatal("the re-enrolled handle reports no catalogue")
	}
	if _, err := f.attachment.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.attachment.CompletedWorkspaceCatalogue(); ok {
		t.Fatal("a closed handle reports a completed catalogue")
	}
}
