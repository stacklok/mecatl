package mcpbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/identitybroker"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// scheduledRunAttachment is the test attachment of a runtime whose gateway
// routes github and calendar, listed by list with tokens auth issues. Its
// catalogue holds an anonymous route and a static declaration of a gateway
// route, as a scheduled run's attachment does before its listing.
func scheduledRunAttachment(t *testing.T, auth *fakeAuthorizer, list func(string, identitybroker.Token) ([]GatewayTool, error)) *Attachment {
	t.Helper()
	runtime := setupListingRuntime(t, auth, []string{"github", "calendar"}, list)
	runtime.catalogue.routes = append(runtime.catalogue.routes, route{
		backend: "github", spec: tool.ToolSpec{Name: "mcp__github__static", Schema: json.RawMessage(`{"type":"object"}`)},
		oauth: &oauthRoute{}, broker: true,
	})
	runtime.publication = &testPublicationGate{}
	return testAttachment(t, runtime)
}

// scheduledToolList is the tool list setup recorded in these tests.
func scheduledToolList() *identitybroker.ToolList {
	l := identitybroker.NewToolList(
		identitybroker.ToolListServer{Server: "github", Tools: []string{"create_issue", "list_issues"}},
		identitybroker.ToolListServer{Server: "calendar", Tools: []string{"echo"}},
	)
	return &l
}

func scheduledListing(tools *identitybroker.ToolList, servers ...string) contract.ScheduledRunListing {
	return contract.ScheduledRunListing{
		Root: "session", Run: gatewayListingTestRun, Tools: tools, Servers: servers,
		OnLapse: func(context.Context, error) {},
	}
}

// TestScheduledRunCatalogueKeepsOnlyTheRecordedTools: a scheduled run's main
// agent lists each server in its run, and its catalogue keeps only the
// tools setup recorded, in place of the static declaration of a gateway
// route. A tool a server added after setup is neither offered nor callable.
func TestScheduledRunCatalogueKeepsOnlyTheRecordedTools(t *testing.T) {
	auth := &fakeAuthorizer{tokenPrefix: "listing-token-"}
	a := scheduledRunAttachment(t, auth, func(server string, _ identitybroker.Token) ([]GatewayTool, error) {
		if server == "github" {
			return []GatewayTool{
				{Name: "create_issue", InputSchema: objectSchema()},
				{Name: "list_issues", InputSchema: objectSchema(), ReadOnly: true},
				{Name: "delete_repository", InputSchema: objectSchema()},
			}, nil
		}
		return []GatewayTool{{Name: "echo", InputSchema: objectSchema()}}, nil
	})
	listed, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(scheduledToolList(), "github", "calendar"))
	if err != nil {
		t.Fatalf("InstallScheduledRunCatalogue: %v", err)
	}
	if len(listed.MissingTools()) != 0 {
		t.Fatalf("missing = %v, want none", listed.MissingTools())
	}
	want := []string{"mcp__anonymous__status", "mcp__calendar__echo", "mcp__github__create_issue", "mcp__github__list_issues"}
	if got := toolNames(a.Tools()); !reflect.DeepEqual(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	// The returned snapshot is the installed catalogue.
	if got := listed.ToolNames(); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(toolNames(listed.Tools()), want) {
		t.Fatalf("snapshot = %v, want %v", got, want)
	}
	for _, name := range []string{"mcp__github__delete_repository", "mcp__github__static"} {
		if _, ok := a.lookupRoute(name); ok {
			t.Errorf("%s is callable, want neither offered nor callable", name)
		}
	}
	if r, ok := a.lookupRoute("mcp__github__list_issues"); !ok || !r.broker || !r.readOnly || r.signIn {
		t.Fatalf("list_issues route = %+v, %v; want a read-only gateway route", r, ok)
	}
	requests := auth.calls()
	if len(requests) != 2 {
		t.Fatalf("AuthorizeCall requests = %d, want one listing per server", len(requests))
	}
	for i, server := range []string{"github", "calendar"} {
		r := requests[i]
		if r.Method != identitybroker.MethodToolsList || r.Server != server || r.SessionID != "broker-session" ||
			r.RunID != gatewayListingTestRun.ID || r.RunOwner != gatewayListingTestRun.Owner {
			t.Fatalf("request %d = %+v, want the main agent's listing of %s in the run", i, r, server)
		}
	}
}

// TestScheduledRunCatalogueNamesTheMissingTools: a recorded tool the
// listing lacks, as one renamed upstream, lets the run go on with the rest
// and is named; so does a server whose real tools all changed.
func TestScheduledRunCatalogueNamesTheMissingTools(t *testing.T) {
	a := scheduledRunAttachment(t, &fakeAuthorizer{tokenPrefix: "listing-token-"}, func(server string, _ identitybroker.Token) ([]GatewayTool, error) {
		if server == "github" {
			return []GatewayTool{{Name: "create_issue", InputSchema: objectSchema()}, {Name: "list_issues_v2", InputSchema: objectSchema()}}, nil
		}
		return []GatewayTool{{Name: "echo_v2", InputSchema: objectSchema()}}, nil
	})
	listed, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(scheduledToolList(), "github", "calendar"))
	if err != nil {
		t.Fatalf("InstallScheduledRunCatalogue: %v", err)
	}
	if want := []string{"calendar.echo", "github.list_issues"}; !reflect.DeepEqual(listed.MissingTools(), want) {
		t.Fatalf("missing = %v, want %v", listed.MissingTools(), want)
	}
	if got, want := toolNames(a.Tools()), []string{"mcp__anonymous__status", "mcp__github__create_issue"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
}

// TestScheduledRunCatalogueSkipsToolNamesACatalogueRefuses: a listed tool
// whose name a catalogue would refuse is never offered, even one setup
// recorded before it checked names, so it does not fail the run; and such a
// recorded name is not reported missing, so missing_tools holds only names
// a server can list.
func TestScheduledRunCatalogueSkipsToolNamesACatalogueRefuses(t *testing.T) {
	recorded := identitybroker.NewToolList(identitybroker.ToolListServer{Server: "github", Tools: []string{"bad\x07tool", "create_issue", "gone\nname"}})
	a := scheduledRunAttachment(t, &fakeAuthorizer{tokenPrefix: "listing-token-"}, func(string, identitybroker.Token) ([]GatewayTool, error) {
		return []GatewayTool{{Name: "create_issue", InputSchema: objectSchema()}, {Name: "bad\x07tool", InputSchema: objectSchema()}}, nil
	})
	listed, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(&recorded, "github"))
	if err != nil {
		t.Fatalf("InstallScheduledRunCatalogue: %v", err)
	}
	if got, want := toolNames(a.Tools()), []string{"mcp__anonymous__status", "mcp__github__create_issue"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	if got := listed.MissingTools(); len(got) != 0 {
		t.Fatalf("missing = %q, want none", got)
	}
}

// TestScheduledRunCatalogueWithoutAToolListHasNoGatewayTools: a run without
// a grant, or running a named definition, lists nothing, and its catalogue
// drops the static declarations of gateway routes too.
func TestScheduledRunCatalogueWithoutAToolListHasNoGatewayTools(t *testing.T) {
	auth := &fakeAuthorizer{}
	a := scheduledRunAttachment(t, auth, func(string, identitybroker.Token) ([]GatewayTool, error) {
		t.Error("a run without a tool list listed a server")
		return nil, nil
	})
	if _, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(nil, "github")); err != nil {
		t.Fatalf("InstallScheduledRunCatalogue: %v", err)
	}
	if got, want := toolNames(a.Tools()), []string{"mcp__anonymous__status"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	if n := len(auth.calls()); n != 0 {
		t.Fatalf("AuthorizeCall requests = %d, want none", n)
	}
	// Nothing reaches the static gateway route, a query included: the
	// query tool resolves routes through the same catalogue.
	if _, ok := a.lookupRoute("mcp__github__static"); ok {
		t.Fatal("the static gateway route is still callable")
	}
}

// TestScheduledRunCatalogueLapses: a server that lists no tools or only its
// sign-in tool, or whose listing AS-2 refuses with subject_unknown or
// consent_required, is a lapse the owner can fix; nothing is installed.
func TestScheduledRunCatalogueLapses(t *testing.T) {
	for name, tc := range map[string]struct {
		authErr error
		listed  []GatewayTool
	}{
		"no tools":         {},
		"only sign-in":     {listed: []GatewayTool{{Name: gatewaySignInTool, SignIn: true, InputSchema: objectSchema()}}},
		"subject_unknown":  {authErr: identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, "")},
		"consent_required": {authErr: identitybroker.ReasonError(identitybroker.ReasonConsentRequired, "")},
	} {
		t.Run(name, func(t *testing.T) {
			auth := &fakeAuthorizer{tokenPrefix: "listing-token-", script: []error{tc.authErr}}
			a := scheduledRunAttachment(t, auth, func(string, identitybroker.Token) ([]GatewayTool, error) { return tc.listed, nil })
			before := toolNames(a.Tools())
			_, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(scheduledToolList(), "github"))
			if server, ok := contract.LapsedServer(err); !errors.Is(err, contract.ErrScheduledRunLapsed) || !ok || server != "github" {
				t.Fatalf("InstallScheduledRunCatalogue = %v, want a lapse naming github", err)
			}
			if got := toolNames(a.Tools()); !reflect.DeepEqual(got, before) {
				t.Fatalf("tools after a lapse = %v, want the catalogue unchanged", got)
			}
			if a.scheduledRunLapse() != nil {
				t.Fatal("a lapsed listing marked the attachment as a scheduled run's")
			}
		})
	}
}

// TestScheduledRunCatalogueLapsesOnALaterServer: a lapse on the second
// server listed, after the first listed its tools, installs nothing.
func TestScheduledRunCatalogueLapsesOnALaterServer(t *testing.T) {
	auth := &fakeAuthorizer{tokenPrefix: "listing-token-"}
	a := scheduledRunAttachment(t, auth, func(server string, _ identitybroker.Token) ([]GatewayTool, error) {
		if server == "github" {
			return []GatewayTool{{Name: "create_issue", InputSchema: objectSchema()}}, nil
		}
		return []GatewayTool{{Name: gatewaySignInTool, SignIn: true, InputSchema: objectSchema()}}, nil
	})
	before := toolNames(a.Tools())
	_, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(scheduledToolList(), "github", "calendar"))
	if server, ok := contract.LapsedServer(err); !errors.Is(err, contract.ErrScheduledRunLapsed) || !ok || server != "calendar" {
		t.Fatalf("InstallScheduledRunCatalogue = %v, want a lapse naming calendar", err)
	}
	if got := toolNames(a.Tools()); !reflect.DeepEqual(got, before) || len(auth.calls()) != 2 {
		t.Fatalf("tools after a lapse on calendar = %v after %d listings, want %v after both", got, len(auth.calls()), before)
	}
}

// TestScheduledRunCatalogueIsNotInstalledAfterShutdown: a listing that ends
// after the runtime's shutdown began installs nothing.
func TestScheduledRunCatalogueIsNotInstalledAfterShutdown(t *testing.T) {
	var a *Attachment
	a = scheduledRunAttachment(t, &fakeAuthorizer{tokenPrefix: "listing-token-"}, func(string, identitybroker.Token) ([]GatewayTool, error) {
		gate := a.runtime.publication.(*testPublicationGate)
		gate.mu.Lock()
		gate.closed = true
		gate.mu.Unlock()
		return []GatewayTool{{Name: "echo", InputSchema: objectSchema()}}, nil
	})
	before := toolNames(a.Tools())
	if _, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(scheduledToolList(), "calendar")); err == nil {
		t.Fatal("InstallScheduledRunCatalogue after shutdown began succeeded")
	}
	if got := toolNames(a.Tools()); !reflect.DeepEqual(got, before) || a.scheduledRunLapse() != nil {
		t.Fatalf("tools after shutdown = %v, want the catalogue unchanged", got)
	}
}

// TestScheduledRunCatalogueFailsOnAnyOtherFailure: any other refusal, and a
// gateway that does not answer, fail the listing without being a lapse.
func TestScheduledRunCatalogueFailsOnAnyOtherFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		authErr error
		listErr error
		servers []string
	}{
		"resource_denied":     {authErr: identitybroker.ReasonError(identitybroker.Reason("resource_denied"), ""), servers: []string{"github"}},
		"unavailable":         {authErr: &identitybroker.Error{Code: identitybroker.CodeUnavailable}, servers: []string{"github"}},
		"a 503":               {listErr: errors.New("vMCP answered 503"), servers: []string{"github"}},
		"a server not routed": {servers: []string{"jira"}},
	} {
		t.Run(name, func(t *testing.T) {
			auth := &fakeAuthorizer{tokenPrefix: "listing-token-", script: []error{tc.authErr}}
			a := scheduledRunAttachment(t, auth, func(string, identitybroker.Token) ([]GatewayTool, error) {
				return []GatewayTool{{Name: "create_issue", InputSchema: objectSchema()}}, tc.listErr
			})
			_, err := a.InstallScheduledRunCatalogue(t.Context(), scheduledListing(scheduledToolList(), tc.servers...))
			if err == nil || errors.Is(err, contract.ErrScheduledRunLapsed) {
				t.Fatalf("InstallScheduledRunCatalogue = %v, want a failure that is not a lapse", err)
			}
			if tc.authErr != nil {
				var brokerErr *identitybroker.Error
				if !errors.As(err, &brokerErr) {
					t.Fatalf("error = %v, want the broker's refusal", err)
				}
			}
		})
	}
}

// TestScheduledRunGatewayCallLapseEndsTheRun: in a scheduled run, a call
// answered with connection_required, or refused with subject_unknown or
// consent_required, reports the lapse before it returns and shows the model
// no connect link. Elsewhere the same call carries the link.
func TestScheduledRunGatewayCallLapseEndsTheRun(t *testing.T) {
	const link = "https://gateway.example/v1/mcp/broker/connect"
	for name, tc := range map[string]struct {
		authErr error
		missing bool
		code    string
	}{
		"connection_required": {missing: true, code: "connection_required"},
		"subject_unknown":     {authErr: identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, ""), code: "connection_required"},
		"consent_required":    {authErr: identitybroker.ReasonError(identitybroker.ReasonConsentRequired, ""), code: "consent_required"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGatewayFixture(t, gatewayFixtureOptions{connectLink: link})
			if tc.authErr != nil {
				f.auth.script = []error{tc.authErr}
			}
			if tc.missing {
				f.g.MissingConnection("github", "https://gateway.example/connect/github")
			}
			var mu sync.Mutex
			var lapses []error
			f.attachment.mu.Lock()
			f.attachment.scheduledLapse = func(_ context.Context, err error) {
				mu.Lock()
				defer mu.Unlock()
				lapses = append(lapses, err)
			}
			f.attachment.mu.Unlock()
			res, err := f.execute(mainAgent(t), t, "call-1", gatewayTestArgs)
			wantRow(t, res, err, outcomeScheduledRunLapsed("github", tc.code))
			if strings.Contains(res.Content, "https://") {
				t.Fatalf("result %q shows the model a link", res.Content)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(lapses) != 1 || !errors.Is(lapses[0], contract.ErrScheduledRunLapsed) || strings.Contains(lapses[0].Error(), "https://") {
				t.Fatalf("lapses reported = %v, want one, without a link", lapses)
			}
			if server, ok := contract.LapsedServer(lapses[0]); !ok || server != "github" {
				t.Fatalf("lapse reported %v, want it to name github", lapses[0])
			}
		})
	}
	// Reporting the lapse cancels the run, and with it the call's context,
	// before the report returns; the call still returns the lapse, not the
	// cancellation.
	t.Run("the report cancels the run", func(t *testing.T) {
		f := newGatewayFixture(t, gatewayFixtureOptions{connectLink: link})
		f.g.MissingConnection("github", "https://gateway.example/connect/github")
		ctx, cancel := context.WithCancel(mainAgent(t))
		defer cancel()
		f.attachment.mu.Lock()
		f.attachment.scheduledLapse = func(callCtx context.Context, _ error) {
			cancel()
			<-callCtx.Done()
		}
		f.attachment.mu.Unlock()
		res, err := f.execute(ctx, t, "call-1", gatewayTestArgs)
		wantRow(t, res, err, outcomeScheduledRunLapsed("github", "connection_required"))
	})
	// A call that completes, or fails some other way, is no lapse.
	f := newGatewayFixture(t, gatewayFixtureOptions{connectLink: link})
	f.auth.script = []error{identitybroker.ReasonError(identitybroker.ReasonDenied, "")}
	f.attachment.scheduledLapse = func(context.Context, error) { t.Error("a denial was reported as a lapse") }
	res, err := f.execute(mainAgent(t), t, "call-1", gatewayTestArgs)
	wantRow(t, res, err, outcomeDenied)
	if res, err := f.execute(mainAgent(t), t, "call-2", gatewayTestArgs); err != nil || res.IsError {
		t.Fatalf("a completed call = %+v, %v", res, err)
	}
}

// TestScheduledRunCatalogueNeedsItsLapseReport refuses a listing that could
// not end the run on a lapse.
func TestScheduledRunCatalogueNeedsItsLapseReport(t *testing.T) {
	a := scheduledRunAttachment(t, &fakeAuthorizer{}, nil)
	l := scheduledListing(scheduledToolList(), "github")
	l.OnLapse = nil
	if _, err := a.InstallScheduledRunCatalogue(t.Context(), l); err == nil {
		t.Fatal("InstallScheduledRunCatalogue without OnLapse succeeded")
	}
}

// blockingAuthorizer holds each listing's authorization until its context
// ends or release is closed, telling started once it holds one.
type blockingAuthorizer struct {
	*fakeAuthorizer
	started chan struct{}
	once    sync.Once
	release chan struct{}
}

func (b *blockingAuthorizer) AuthorizeCall(ctx context.Context, req identitybroker.AuthorizeCallRequest) (identitybroker.Authorization, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-ctx.Done():
		return identitybroker.Authorization{}, ctx.Err()
	case <-b.release:
	}
	return b.fakeAuthorizer.AuthorizeCall(ctx, req)
}

// blockedScheduledRun starts a scheduled run's listing of calendar on an
// attachment whose listing blocks, and returns the attachment, its
// catalogue before the listing, the listing's authorizer, and the listing's
// result once it returns.
func blockedScheduledRun(t *testing.T) (*Attachment, *attachmentCatalogue, *blockingAuthorizer, <-chan error) {
	t.Helper()
	auth := &blockingAuthorizer{fakeAuthorizer: &fakeAuthorizer{tokenPrefix: "listing-token-"}, started: make(chan struct{}), release: make(chan struct{})}
	runtime := testAnonymousRuntime(t)
	WithGatewayCalls(testGateway{endpoint: "https://gateway.example/mcp", resource: "https://gateway.example/mcp", client: &http.Client{},
		list: func(string, identitybroker.Token) ([]GatewayTool, error) {
			return []GatewayTool{{Name: "echo", InputSchema: objectSchema()}}, nil
		}},
		GatewayCalls{Authorizer: auth, Reporter: auth, Credentials: gatewayListingCredentials(), Servers: []string{"calendar"}})(runtime)
	runtime.publication = &testPublicationGate{}
	a := testAttachment(t, runtime)
	a.mu.RLock()
	before := a.catalogue
	a.mu.RUnlock()
	done := make(chan error, 1)
	go func() {
		_, err := a.InstallScheduledRunCatalogue(context.WithoutCancel(t.Context()), scheduledListing(scheduledToolList(), "calendar"))
		done <- err
	}()
	select {
	case <-auth.started:
	case err := <-done:
		t.Fatalf("the listing returned %v before it blocked", err)
	}
	return a, before, auth, done
}

// wantNothingInstalled fails t if a's catalogue is no longer before or a is
// marked as a scheduled run's.
func wantNothingInstalled(t *testing.T, a *Attachment, before *attachmentCatalogue) {
	t.Helper()
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.catalogue != before || a.scheduledLapse != nil {
		t.Fatal("the listing installed its catalogue")
	}
}

// TestScheduledRunListingEndsWhenItsSessionIsDeleted: deleting the session
// while its run's listing is blocked cancels the listing, which installs
// nothing, and the delete waits for it to end.
func TestScheduledRunListingEndsWhenItsSessionIsDeleted(t *testing.T) {
	a, before, auth, done := blockedScheduledRun(t)
	t.Cleanup(func() {
		select {
		case <-auth.release:
		default:
			close(auth.release)
		}
	})
	deleted := make(chan error, 1)
	go func() {
		_, err := a.runtime.DeleteSession(context.WithoutCancel(t.Context()), "session")
		deleted <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("InstallScheduledRunCatalogue = %v, want it cancelled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deleting the session did not cancel its run's listing")
	}
	if err := <-deleted; err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	wantNothingInstalled(t, a, before)
}

// TestScheduledRunListingIsNotInstalledOnAClosedAttachment: closing the
// attachment while its run's listing is blocked waits for the listing, which
// then installs nothing.
func TestScheduledRunListingIsNotInstalledOnAClosedAttachment(t *testing.T) {
	a, before, auth, done := blockedScheduledRun(t)
	closed := make(chan error, 1)
	go func() {
		_, err := a.Close(context.WithoutCancel(t.Context()))
		closed <- err
	}()
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while the listing ran, want it to wait", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(auth.release)
	if err := <-done; !errors.Is(err, contract.ErrAttachmentClosed) {
		t.Fatalf("InstallScheduledRunCatalogue = %v, want ErrAttachmentClosed", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	wantNothingInstalled(t, a, before)
}
