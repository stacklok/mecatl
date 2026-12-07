package app

import (
	"context"
	"crypto"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/authserverclient"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// The tests in this file build Mecatl with the real AS-1, external to the
// build, as the identity broker's AS-1 and the bundled MCP broker's AS-2 for
// a protected calendar route. None is parallel: the protected route's AS-2
// reads an environment variable.

// gatewayBuild is a Built whose identity broker converts and gets ID-JAGs at
// the real AS-1, behind as1, with Alice signed in there.
type gatewayBuild struct {
	h     *identityharness.Harness
	built *Built
	as1   *identityharness.FaultTransport
	// access is Alice's access token from her sign-in before the build.
	access identitybroker.Token
	// auditFile is where the broker's audit events go; the gateway's go to
	// its sibling, identityBrokerGatewayAuditFile.
	auditFile string
}

// gatewayTestServer is the protected route the gateway routes.
const gatewayTestServer = "calendar"

// wantAct is the act claim of an ID-JAG, and of the gateway token AS-2
// redeems it for, naming agentID of the test trust domain.
func wantAct(agentID string) map[string]any {
	actIssuer := identitybroker.ActorIssuer(brokerconfigtest.TrustDomain)
	return map[string]any{"iss": actIssuer, "sub": actIssuer + "/agent/" + agentID}
}

// buildWithRealAS1 builds with the real AS-1, issuing ID-JAGs for AS-2 and
// checking actor tokens with the built broker's verifier, a protected
// calendar route with the embedded gateway's signing key, and gateways, the
// broker's gateway entries, after edit changes the configuration. trustAS1
// makes AS-2 trust AS-1 and signs Alice in at AS-2, so AS-2 resolves her.
func buildWithRealAS1(t *testing.T, trustAS1 bool, gateways []identitybroker.GatewayEntry, edit func(*Config)) *gatewayBuild {
	t.Helper()
	h := identityharness.New(t)
	a := as1servertest.Start(t, h, as1servertest.IssueIDJAGs(brokerconfigtest.TrustDomain, as2TestIssuer, as2TestIssuer+"/mcp"))
	access := a.SignIn(t, as1servertest.SignIn{User: identityharness.Alice})
	as1HTTP := a.HTTPClient()
	faults := identityharness.NewFaultTransport(as1HTTP.Transport, a.Server.TokenEndpoint())
	as1HTTP.Transport = faults
	cfg := Config{
		UseMock: true, NoSoul: true, NoShell: true,
		IdentityBroker: true, MCPAuthority: protectedBrokerAuthority(),
		// The file's broker client key is the one AS-1 registered.
		IdentityBrokerConfigFile: brokerconfigtest.Write(t, brokerconfigtest.Options{BrokerClientKey: a.Key, Gateways: gateways}).Path,
		IdentityBrokerAS1: &IdentityBrokerAS1{
			Issuer: a.Issuer(), TokenEndpoint: a.Server.TokenEndpoint(), HTTPClient: as1HTTP, ActorTokens: a.Server,
		},
	}
	if len(gateways) != 0 {
		cfg.MCPAuthority = protectedBrokerAuthorityWithKey(t)
	}
	if edit != nil {
		edit(&cfg)
	}
	if trustAS1 {
		// After edit, so the provider replaces that of every route edit set.
		trustAS1ForSignIn(t, &cfg, mcpbrokertest.AS1{
			Issuer: a.Issuer(), JWKSURL: a.JWKSURL(), ActorIssuer: identitybroker.ActorIssuer(brokerconfigtest.TrustDomain), Harness: h,
		})
	}
	cfg = isolateConfig(t, cfg)
	built, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(built.Close)
	if built.identityBrokerCore == nil {
		t.Fatal("startup built no real identity broker core")
	}
	if trustAS1 {
		signInAtAS2(t, h, built, identityharness.Alice)
	}
	return &gatewayBuild{h: h, built: built, as1: faults, access: access, auditFile: cfg.IdentityBrokerAuditFile}
}

// trustAS1ForSignIn makes cfg's AS-2 trust as1, an AS-1 the test runs
// outside the build, as production trusts its hosted AS-1, and readies AS-2
// for sign-in (signInReady).
func trustAS1ForSignIn(t *testing.T, cfg *Config, as1 mcpbrokertest.AS1) {
	t.Helper()
	cfg.IdentityBrokerAS1.AS2Trust = mcpbrokertest.Trust(t, as1, as2TestIssuer)
	signInReady(t, cfg)
}

// trustHostedAS1ForSignIn registers cfg's AS-2 at h's company IdP, the hosted
// AS-1's upstream, so AS-2 trusts the hosted AS-1 from its configuration, as
// production does, fetching its keys from loopback; and readies AS-2 for
// sign-in (signInReady).
func trustHostedAS1ForSignIn(t *testing.T, cfg *Config, h *identityharness.Harness) {
	t.Helper()
	as2 := &IdentityBrokerAS2Client{AS1AllowPrivateAddresses: true}
	as2.UpstreamClientID, as2.UpstreamClientSecretFile, as2.AS1CAFile = as2signin.RegisterAtIdP(t, h, as2TestIssuer)
	cfg.IdentityBrokerHostedAS1.AS2 = as2
	signInReady(t, cfg)
}

// signInReady has cfg's AS-2 register the sign-in client
// as2signin.SignIn uses, and its OAuth routes' provider sign users in at
// once, so signInAtAS2 can sign users in.
func signInReady(t *testing.T, cfg *Config) {
	t.Helper()
	cfg.MCPBrokerTestSeam = mcpbrokertest.SignInSeam()
	declaration, _ := cfg.MCPAuthority.Broker()
	authorize, token := as2signin.Provider(t)
	routes := slices.Clone(declaration.Routes)
	for i, route := range routes {
		oauth := route.Auth.OAuth
		if oauth == nil || oauth.Upstream == nil || oauth.Upstream.OAuth2 == nil {
			continue
		}
		o, upstream, oauth2 := *oauth, *oauth.Upstream, *oauth.Upstream.OAuth2
		oauth2.AuthorizationEndpoint, oauth2.TokenEndpoint = authorize, token
		upstream.OAuth2, o.Upstream = &oauth2, &upstream
		routes[i].Auth.OAuth = &o
	}
	declaration.Routes = routes
	cfg.MCPAuthority = mcpauthority.NewBroker(declaration)
}

// signInAtAS2 signs user in at built's AS-2, configured by
// trustAS1ForSignIn with h's IdP as its company IdP, and returns AS-2's user
// for them, the sub of the gateway tokens AS-2 issues for them.
func signInAtAS2(t *testing.T, h *identityharness.Harness, built *Built, user string) string {
	t.Helper()
	mux := http.NewServeMux()
	if err := built.MountMCPBrokerHandlers(mux); err != nil {
		t.Fatalf("MountMCPBrokerHandlers: %v", err)
	}
	sub, _ := jwtClaims(t, as2signin.SignIn(t, h, mux, as2TestIssuer, as2TestIssuer+"/mcp", user))["sub"].(string)
	if sub == "" {
		t.Fatalf("%s's AS-2 access token names no user", user)
	}
	return sub
}

func (g *gatewayBuild) owner() identitybroker.Owner {
	return identitybroker.Owner{Issuer: g.h.IdP.Issuer(), Subject: identityharness.Alice}
}

// open opens a broker session for Alice holding a grant with her access
// token, through the boundary Mecatl calls, and registers its main agent. It
// returns the session, the agent's credential, and the access token it
// opened with.
func (g *gatewayBuild) open(t *testing.T) (identitybroker.Session, identitybroker.Token, string) {
	t.Helper()
	access := g.access.Value()
	s, err := g.built.IdentityBroker.OpenSession(t.Context(), identitybroker.OpenSessionRequest{
		HostSessionID: "hostS42", Incarnation: string(session.NewIncarnationID()), Owner: g.owner(),
		AccessToken: g.access,
	})
	if err != nil || !s.HoldsRefreshToken {
		t.Fatalf("OpenSession = %+v, %v; want a session holding a grant", s, err)
	}
	reg, err := g.built.IdentityBroker.RegisterAgent(t.Context(), identitybroker.RegisterAgentRequest{
		SessionID: s.ID, HostSessionID: s.HostSessionID, Owner: s.Owner, Incarnation: s.Incarnation,
		Definition: builtinMainRef(),
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	return s, reg.Credential, access
}

func (g *gatewayBuild) call(s identitybroker.Session, cred identitybroker.Token) identitybroker.AuthorizeCallRequest {
	return identitybroker.AuthorizeCallRequest{
		SessionID: s.ID, Credential: cred, OperationID: "op-1", RunID: "R42", RunOwner: g.owner(),
		Method: identitybroker.MethodToolsCall, Server: gatewayTestServer, Tool: "calendar.list_events",
		ArgumentsSHA256: strings.Repeat("ab", 32), ToolCallID: "toolu_1",
	}
}

// wantBrokerError fails t unless err is a broker error with code and, when
// set, reason.
func wantBrokerError(t *testing.T, err error, code identitybroker.Code, reason identitybroker.Reason) {
	t.Helper()
	var e *identitybroker.Error
	if !errors.As(err, &e) || e.Code != code || (reason != "" && e.Reason != reason) {
		t.Fatalf("error = %v, want %s %s", err, code, reason)
	}
}

// jwtSegmentText returns the decoded header (i 0) or payload (i 1) of a
// compact JWS as text.
func jwtSegmentText(t *testing.T, token string, i int) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("a token has %d parts, want a compact JWS", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[i])
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// jwtClaims returns a compact JWS's claims.
func jwtClaims(t *testing.T, token string) map[string]any {
	t.Helper()
	var claims map[string]any
	if err := json.Unmarshal([]byte(jwtSegmentText(t, token, 1)), &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

// TestBuildBindsAS2ToTheIdentityBrokerGateway shows startup binds the bundled
// MCP broker's AS-2 to the identity broker's gateway: a call gets an ID-JAG at
// AS-1 and a gateway token at the real AS-2 naming the agent as the actor and
// the broker as the client.
func TestBuildBindsAS2ToTheIdentityBrokerGateway(t *testing.T) {
	g := buildWithRealAS1(t, true, embeddedEntry(gatewayTestServer), nil)
	if got := g.built.identityBrokerAS2; got == nil || got.Issuer != as2TestIssuer || got.TokenEndpoint != as2TestIssuer+"/oauth/token" || got.Resource != as2TestIssuer+"/mcp" {
		t.Fatalf("AS-2 = %+v, want the entry's", got)
	}
	s, cred, _ := g.open(t)
	auth, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
	if err != nil {
		t.Fatalf("AuthorizeCall: %v", err)
	}
	if n := g.as1.Count(identityharness.KindIDJAG); n != 1 {
		t.Fatalf("sent %d ID-JAG exchanges, want 1", n)
	}
	jags := readAudit(t, g.auditFile, identitybroker.TypeIDJAG)
	if len(jags) != 1 || !strings.HasPrefix(jags[0].subject(identitybroker.SubjectAgentActorID), "ag_") {
		t.Fatalf("ID-JAG events = %v, want one naming an ag_ agent", jags)
	}
	agentID := jags[0].subject(identitybroker.SubjectAgentActorID)
	v := jwtClaims(t, auth.GatewayToken.Value())
	if v["client_id"] != identitybroker.BrokerClientID ||
		!reflect.DeepEqual(v["act"], wantAct(agentID)) ||
		!reflect.DeepEqual(v["aud"], []any{as2TestIssuer + "/mcp"}) {
		t.Fatalf("gateway token claims = %v, want act %v, client_id %s, and aud the vMCP", v, wantAct(agentID), identitybroker.BrokerClientID)
	}
}

// TestBuildIdentityBrokerUnboundGatewayIsUnavailable shows a gateway whose
// AS-2 shutdown unbound refuses calls as unavailable before asking AS-1 for
// an ID-JAG. Startup never leaves a gateway unbound: it refuses an entry
// without the embedded gateway (TestBuildRefusesADisagreeingGatewayEntry).
func TestBuildIdentityBrokerUnboundGatewayIsUnavailable(t *testing.T) {
	t.Run("unbound at shutdown", func(t *testing.T) {
		g := buildWithRealAS1(t, true, embeddedEntry(gatewayTestServer), nil)
		s, cred, _ := g.open(t)
		if _, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred)); err != nil {
			t.Fatalf("AuthorizeCall before shutdown: %v", err)
		}
		g.built.Close()
		req := g.call(s, cred)
		req.OperationID = "op-2"
		_, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), req)
		wantBrokerError(t, err, identitybroker.CodeUnavailable, "")
		if n := g.as1.Count(identityharness.KindIDJAG); n != 1 {
			t.Fatalf("sent %d ID-JAG exchanges, want only the one before shutdown", n)
		}
	})
}

// TestBuildCloseFinishesACallInFlightBeforeTheMCPBroker shows shutdown
// unbinds AS-2, waiting for a call in flight, before it closes the MCP broker
// that serves AS-2: the call held at its ID-JAG exchange while Close runs
// still gets its gateway token.
func TestBuildCloseFinishesACallInFlightBeforeTheMCPBroker(t *testing.T) {
	g := buildWithRealAS1(t, true, embeddedEntry(gatewayTestServer), nil)
	s, cred, _ := g.open(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	// A failed assertion still lets the call in flight finish.
	release := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(release)
	g.as1.OnNext(identityharness.KindIDJAG, func() {
		close(entered)
		<-proceed
	})
	type result struct {
		auth identitybroker.Authorization
		err  error
	}
	called := make(chan result, 1)
	go func() {
		auth, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
		called <- result{auth, err}
	}()
	const limit = 30 * time.Second
	select {
	case <-entered:
	case <-time.After(limit):
		t.Fatal("the call never reached AS-1")
	}

	closed := make(chan struct{})
	go func() {
		g.built.Close()
		close(closed)
	}()
	// Wait until Close has unbound AS-2. A probe call, already cancelled,
	// fails either way without reaching AS-1, but only one that found AS-2
	// bound was given an attempt.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	deadline := time.Now().Add(limit)
	for i := 0; ; i++ {
		if time.Now().After(deadline) {
			t.Fatal("Close never unbound AS-2")
		}
		probe := g.call(s, cred)
		probe.OperationID = fmt.Sprintf("probe-%d", i)
		_, err := g.built.IdentityBroker.AuthorizeCall(cancelled, probe)
		// The probe's refusal is queued, so wait for its record.
		var last auditEvent
		for last.extra(auditsink.ExtraOperationID) != probe.OperationID {
			if time.Now().After(deadline) {
				t.Fatal("the probe's refusal was never recorded")
			}
			if d := readAudit(t, g.auditFile, identitybroker.TypeToolDecision); len(d) > 0 {
				last = d[len(d)-1]
			}
			time.Sleep(time.Millisecond)
		}
		if err != nil && last.extra(auditsink.ExtraAttemptID) == "" {
			wantBrokerError(t, err, identitybroker.CodeUnavailable, "")
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-closed:
		t.Fatal("Close returned while a call was in flight")
	default:
	}

	release()
	select {
	case got := <-called:
		if got.err != nil || got.auth.GatewayToken.IsZero() {
			t.Fatalf("the call in flight = %+v, %v; want a gateway token from the open MCP broker", got.auth, got.err)
		}
	case <-time.After(limit):
		t.Fatal("the call in flight never finished")
	}
	select {
	case <-closed:
	case <-time.After(limit):
		t.Fatal("Close never returned")
	}
}

// TestBuildConfiguresNoGatewayWithoutRoutedServers shows an embedded gateway
// entry routing no servers, or no entry, gives the identity broker no
// gateway: a session holding a grant is denied without an ID-JAG request. The
// entry still sets AS-2 up, with the operator's signing key; without one there
// is no AS-2, as with the identity broker off.
func TestBuildConfiguresNoGatewayWithoutRoutedServers(t *testing.T) {
	for name, tc := range map[string]struct {
		gateways []identitybroker.GatewayEntry
		as2      bool
	}{
		"an entry routing no servers": {embeddedEntry(), true},
		"no entry":                    {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := buildWithRealAS1(t, false, tc.gateways, nil)
			if got := g.built.identityBrokerAS2 != nil; got != tc.as2 {
				t.Fatalf("startup set up AS-2: %v, want %v", got, tc.as2)
			}
			if g.built.mcpBrokerGatewayServers != nil {
				t.Fatalf("gateway servers = %v, want none", g.built.mcpBrokerGatewayServers)
			}
			s, cred, _ := g.open(t)
			_, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
			wantBrokerError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied)
			if n := g.as1.Count(identityharness.KindIDJAG); n != 0 {
				t.Fatalf("sent %d ID-JAG exchanges, want none", n)
			}
		})
	}
}

// TestIdentityBrokerTokensStayOutOfSessionsAndLogs authorizes a call and a
// refused one, then runs a prompt, and looks for every token the call
// involved in the session's transcript and events, the diagnostics, the
// environment, the errors, and the broker's records (#2535 done-when 8). The
// same places must not carry the client assertions the broker sent to AS-1,
// and no assertion may carry a token. Its run makes no tool call; a real
// gateway tool call's transcript and events are scanned by mecak8s's
// TestIdentityBrokerSessionToolCallThroughGateway.
func TestIdentityBrokerTokensStayOutOfSessionsAndLogs(t *testing.T) {
	diag := &recordingDiag{}
	g := buildWithRealAS1(t, true, embeddedEntry(gatewayTestServer), func(cfg *Config) {
		cfg.Diagnostics = diag
		cfg.UseMock, cfg.MockProvider = false, mockllm.New(mockllm.TextTurn("done"))
	})
	s, cred, access := g.open(t)
	auth, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
	if err != nil {
		t.Fatalf("AuthorizeCall: %v", err)
	}
	var errs []error
	g.as1.FailNext(identityharness.KindIDJAG, identityharness.Fault{Error: "invalid_request", Reason: "denied"})
	refused := g.call(s, cred)
	refused.OperationID = "op-2"
	_, err = g.built.IdentityBroker.AuthorizeCall(t.Context(), refused)
	errs = append(errs, err)

	ctx := session.WithPrincipal(t.Context(), &session.Principal{Issuer: g.h.IdP.Issuer(), Subject: identityharness.Alice, GrantType: session.GrantTypeUser})
	sess, err := g.built.Service.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := g.built.Service.StartRun(ctx, sess.ID, "hello")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	var out strings.Builder
	var events int
	for ev := range run.Events() {
		events++
		fmt.Fprintf(&out, "%+v\n", ev)
	}
	g.built.Service.FinishRun(sess.ID, run)
	if events == 0 {
		t.Fatal("the run emitted no events")
	}
	transcript, err := g.built.Service.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if transcript.Conversation == nil || transcript.Conversation.Len() == 0 {
		t.Fatal("the session has no transcript")
	}
	fmt.Fprintf(&out, "%+v %+v\n", transcript, transcript.Conversation.Messages)
	if raw, err := json.Marshal(transcript); err == nil {
		out.Write(raw)
	}
	if stream, err := g.built.Service.StreamSessionEvents(ctx, sess.ID); err == nil {
		for ev, err := range stream {
			fmt.Fprintf(&out, "%+v %v\n", ev, err)
		}
	}

	secrets := []string{auth.GatewayToken.Value(), cred.Value(), access}
	var assertions []string
	for _, r := range g.as1.Requests() {
		secrets = append(secrets, r.IssuedToken, r.Assertion)
		assertions = append(assertions, r.ClientAssertion)
	}
	distinct := func(in []string) []string {
		return slices.Compact(slices.Sorted(slices.Values(slices.DeleteFunc(in, func(s string) bool { return s == "" }))))
	}
	secrets, assertions = distinct(secrets), distinct(assertions)
	if len(assertions) == 0 {
		t.Fatal("captured no client assertions")
	}
	// The gateway token, the credential, the access token, the session's
	// refresh token, and the first call's ID-JAG; the refusal was answered
	// without reaching AS-1.
	if len(secrets) != 5 {
		t.Fatalf("captured %d distinct tokens, want 5", len(secrets))
	}

	for _, err := range errs {
		if err == nil {
			t.Fatal("a refusal returned no error")
		}
		fmt.Fprintf(&out, "%v %+v\n", err, err)
	}
	fmt.Fprintf(&out, "%v %+v %#v\n", auth, auth, auth)
	// Every audit event the broker and the embedded gateway wrote, after
	// Close sends the queued ones.
	g.built.Close()
	if len(readAudit(t, g.auditFile, identitybroker.TypeIDJAG)) == 0 || len(readAudit(t, g.auditFile, identitybroker.TypeToolDecision)) < 2 {
		t.Fatal("the audit file lacks the ID-JAG and the two decisions")
	}
	auditRaw, err := os.ReadFile(g.auditFile)
	if err != nil {
		t.Fatal(err)
	}
	out.Write(auditRaw)
	// The gateway writes to a file of its own, beside the broker's.
	gatewayRaw, err := os.ReadFile(identityBrokerGatewayAuditFile(Config{IdentityBrokerAuditFile: g.auditFile}))
	if err != nil {
		t.Fatalf("read the gateway's audit file: %v", err)
	}
	out.Write(gatewayRaw)
	msgs, attrs := diag.snapshot()
	if len(msgs) == 0 {
		t.Fatal("captured no diagnostics")
	}
	fmt.Fprintf(&out, "%v %+v\n", msgs, attrs)
	out.WriteString(strings.Join(os.Environ(), "\n"))
	leaks := func(text string, needles []string) bool {
		for _, n := range needles {
			if strings.Contains(text, n) {
				return true
			}
		}
		return false
	}
	both := append(slices.Clone(secrets), assertions...)
	// Positive control: a captured token and a captured client assertion
	// logged through a diagnostics sink, formatted as the scan formats
	// diagnostics, are each found.
	for name, planted := range map[string]string{"gateway token": auth.GatewayToken.Value(), "client assertion": assertions[0]} {
		control := &recordingDiag{}
		control.Log(t.Context(), port.LevelWarn, "planted", "value", planted)
		cMsgs, cAttrs := control.snapshot()
		if !leaks(out.String()+fmt.Sprintf("%v %+v\n", cMsgs, cAttrs), both) {
			t.Fatalf("the scan missed a %s planted in the diagnostics", name)
		}
	}
	if leaks(out.String(), both) {
		t.Fatal("a transcript, event, diagnostic, error, record, the environment, or a formatted authorization carries a token or a client assertion")
	}
	// An assertion is signed over its header and payload, so look for a token
	// in their decoded text.
	for _, a := range assertions {
		if leaks(jwtSegmentText(t, a, 0)+jwtSegmentText(t, a, 1), secrets) {
			t.Fatal("a client assertion carries a token")
		}
	}
}

// TestBuildInstallsGatewayCallsOnlyWithGatewayServers shows the MCP broker
// sends calls through the identity broker's gateway only for the servers its
// gateway entry routes, and only with the identity broker on.
func TestBuildInstallsGatewayCallsOnlyWithGatewayServers(t *testing.T) {
	t.Run("with gateway servers", func(t *testing.T) {
		g := buildWithRealAS1(t, true, embeddedEntry(gatewayTestServer), nil)
		if got := g.built.mcpBrokerGatewayServers; !slices.Equal(got, []string{gatewayTestServer}) {
			t.Fatalf("gateway servers = %v, want [%s]", got, gatewayTestServer)
		}
	})
	t.Run("without gateway servers", func(t *testing.T) {
		g := buildWithRealAS1(t, true, embeddedEntry(), nil)
		if g.built.identityBrokerAS2 == nil {
			t.Fatal("startup set up no AS-2")
		}
		if got := g.built.mcpBrokerGatewayServers; got != nil {
			t.Fatalf("gateway servers = %v, want none", got)
		}
	})
	t.Run("without the identity broker", func(t *testing.T) {
		built, err := buildIsolated(t, t.Context(), Config{
			Workspace: t.TempDir(), UseMock: true, NoSoul: true, NoShell: true,
			MCPAuthority: protectedBrokerAuthority(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(built.Close)
		if built.MCPBroker == nil || built.IdentityBroker != nil {
			t.Fatalf("broker=%v identity broker=%v, want only the MCP broker", built.MCPBroker != nil, built.IdentityBroker != nil)
		}
		if got := built.mcpBrokerGatewayServers; got != nil {
			t.Fatalf("gateway servers = %v, want none", got)
		}
	})
}

// TestGatewayInProcessClientRefusesOtherURLs shows the gateway's in-process
// client serves only the gateway endpoint.
func TestGatewayInProcessClientRefusesOtherURLs(t *testing.T) {
	const endpoint = as2TestIssuer + "/mcp"
	served := 0
	client, err := gatewayInProcessClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		w.WriteHeader(http.StatusNoContent)
	}), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	for _, refused := range []string{as2TestIssuer + "/token", "http://broker.example/v1/mcp/broker/mcp", "https://other.example/v1/mcp/broker/mcp", "https://user@broker.example/v1/mcp/broker/mcp"} {
		if resp, err := client.Get(refused); err == nil {
			_ = resp.Body.Close()
			t.Errorf("GET %s succeeded, want a refusal", refused)
		}
	}
	resp, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("GET the endpoint: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || served != 1 {
		t.Fatalf("endpoint status %d after %d handler calls; want 204 from the one call", resp.StatusCode, served)
	}
}

// TestHostedAS1IssuesTheGatewaysIDJAGs builds the production path, the
// identity broker beside a hosted AS-1, with a gateway entry routing a
// protected route: the hosted AS-1 issues a call's ID-JAG for the entry's
// AS-2, naming the agent in act with the broker's trust domain, and checks
// the agent's credential with the broker's verifier, which startup bound.
// AS-2, trusting the hosted AS-1, refuses the ID-JAG as subject_unknown until
// Alice signs in at AS-2, then redeems the next call's for her AS-2 user.
func TestHostedAS1IssuesTheGatewaysIDJAGs(t *testing.T) {
	hb := buildWithHostedAS1(t, embeddedEntry(gatewayTestServer))
	// The hosted AS-1 issues ID-JAGs, and startup bound its actor-token check.
	wantBindRefused(t, hb.built, "already bound")
	g := hb.signIn(t)
	s, cred, _ := g.open(t)
	_, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
	// AS-2 cannot resolve a user not signed in at it: access_denied with
	// subject_unknown, which the broker reports as a failed precondition and
	// does not retry with a new ID-JAG.
	wantBrokerError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSubjectUnknown)
	if redeemed := hb.as2.Requests(); len(redeemed) != 1 {
		t.Fatalf("%d redemptions before Alice signs in at AS-2, want 1", len(redeemed))
	} else if r := redeemed[0]; r.Status != http.StatusBadRequest || r.Code != "access_denied" ||
		identitybroker.NewServerRefusal(r.Status, r.Code, r.Reason).Reason != "subject_unknown" || r.IssuedToken != "" {
		t.Fatalf("redemption before Alice signs in at AS-2 answered %d %q reason %q, want 400 access_denied with subject_unknown", r.Status, r.Code, r.Reason)
	}

	aliceAtAS2 := signInAtAS2(t, hb.h, hb.built, identityharness.Alice)
	call := g.call(s, cred)
	call.OperationID = "op-2"
	auth, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), call)
	if err != nil {
		t.Fatalf("AuthorizeCall after Alice signed in at AS-2: %v", err)
	}
	jags := readAudit(t, g.auditFile, identitybroker.TypeIDJAG)
	redeemed := hb.as2.Requests()
	if len(jags) != 2 || len(redeemed) != 2 {
		t.Fatalf("%d ID-JAG records and %d redemptions, want two of each", len(jags), len(redeemed))
	}
	if r := redeemed[1]; r.Status != http.StatusOK || r.IssuedToken != auth.GatewayToken.Value() {
		t.Fatalf("redemption after Alice signed in at AS-2 answered %d %q, want the gateway token", r.Status, r.Code)
	}
	v := jwtClaims(t, auth.GatewayToken.Value())
	if v["sub"] != aliceAtAS2 || v["client_id"] != identitybroker.BrokerClientID ||
		!reflect.DeepEqual(v["act"], wantAct(jags[1].subject(identitybroker.SubjectAgentActorID))) || !reflect.DeepEqual(v["aud"], []any{as2TestIssuer + "/mcp"}) {
		t.Fatalf("gateway token claims = %v, want sub %s, AS-2's user for Alice, act %v, client_id %s, and aud the vMCP", v, aliceAtAS2, wantAct(jags[1].subject(identitybroker.SubjectAgentActorID)), identitybroker.BrokerClientID)
	}
	issuer := hb.issuer
	for i, r := range redeemed {
		if r.Kind != identityharness.KindRedemption {
			t.Fatalf("request %d to AS-2 is %s, want a redemption", i, r.Kind)
		}
		var header struct{ Typ string }
		if err := json.Unmarshal([]byte(jwtSegmentText(t, r.Assertion, 0)), &header); err != nil || header.Typ != "oauth-id-jag+jwt" {
			t.Fatalf("redemption %d's assertion typ = %q, %v; want an ID-JAG", i, header.Typ, err)
		}
		claims := jwtClaims(t, r.Assertion)
		if claims["iss"] != issuer || claims["aud"] != as2TestIssuer || claims["resource"] != as2TestIssuer+"/mcp" ||
			claims["client_id"] != identitybroker.BrokerClientID || !reflect.DeepEqual(claims["act"], wantAct(jags[i].subject(identitybroker.SubjectAgentActorID))) {
			t.Fatalf("ID-JAG %d claims = %v, want the hosted AS-1's for AS-2 naming %v", i, claims, wantAct(jags[i].subject(identitybroker.SubjectAgentActorID)))
		}
		// AS-1 caps the ID-JAG at the agent credential's expiry.
		jagExp, okJAG := claims["exp"].(float64)
		credExp, okCred := jwtClaims(t, cred.Value())["exp"].(float64)
		if !okJAG || !okCred || jagExp > credExp {
			t.Fatalf("ID-JAG %d expires at %v, want no later than the agent credential's %v", i, claims["exp"], credExp)
		}
	}
}

// TestHostedAS1ComposesAS2sTrust: with an embedded gateway entry and AS-2's
// client, AS-2 trusts the hosted AS-1 by its issuer and key set, with the
// broker's trust domain as the actor's issuer, and signs users in at AS-1's
// upstream IdP with AS-1's subject claim and upstream CA settings, which the
// test sets only on AS-1; without AS-2's client it trusts none. The two
// private-address settings differ, so each reaches only its own request.
func TestHostedAS1ComposesAS2sTrust(t *testing.T) {
	h := identityharness.New(t)
	for name, tc := range map[string]struct {
		gateways []identitybroker.GatewayEntry
		client   bool
	}{
		"an entry routing servers":    {embeddedEntry(gatewayTestServer), true},
		"an entry routing no servers": {embeddedEntry(), true},
		"no AS-2 client":              {embeddedEntry(), false},
	} {
		t.Run(name, func(t *testing.T) {
			const issuer = "https://as1.mecatl.test/as1"
			cfg := entryBuild(t, brokerconfigtest.Options{HostedAS1: true, Gateways: tc.gateways})
			as1 := hostedAS1Config(t, h, issuer)
			as1.SubjectClaim, as1.UpstreamAllowPrivateAddresses = "oid", true
			if tc.client {
				as1.AS2 = &IdentityBrokerAS2Client{
					UpstreamClientID: "mecatl-as2", UpstreamClientSecretFile: "/secrets/as2", AS1CAFile: "/ca/as1.pem", AS1AllowPrivateAddresses: false,
				}
			}
			cfg.IdentityBrokerHostedAS1 = as1
			declaration, _ := cfg.MCPAuthority.Broker()
			parts, err := buildIdentityBroker(t.Context(), cfg, deriveEmbeddedGateway(cfg, declaration, true), as2SigningKey{file: declaration.SigningKeyFile})
			if err != nil {
				t.Fatalf("buildIdentityBroker: %v", err)
			}
			t.Cleanup(parts.release)
			var want *as1Trust
			if tc.client {
				want = &as1Trust{
					Issuer: issuer, JWKSURL: issuer + "/.well-known/jwks.json", CAFile: "/ca/as1.pem", AllowPrivateAddresses: false,
					ActorIssuer: identitybroker.ActorIssuer(brokerconfigtest.TrustDomain),
					CompanyIdP: mcpbroker.AS2CompanyIdP{
						Issuer: h.IdP.Issuer(), ClientID: "mecatl-as2", ClientSecretFile: "/secrets/as2", SubjectClaim: "oid",
						CAFile: as1.UpstreamCAFile, AllowPrivateAddresses: true,
					},
				}
			}
			if !reflect.DeepEqual(parts.as1Trust, want) {
				t.Fatalf("AS-2's trust = %+v, want %+v", parts.as1Trust, want)
			}
		})
	}
}

// TestHostedAS1KeysAtAPrivateAddressNeedTheSetting: AS-2 fetching the hosted
// AS-1's keys from loopback fails startup unless private addresses are
// allowed for that fetch.
func TestHostedAS1KeysAtAPrivateAddressNeedTheSetting(t *testing.T) {
	h := identityharness.New(t)
	cfg := entryBuild(t, brokerconfigtest.Options{HostedAS1: true, Gateways: embeddedEntry(gatewayTestServer)})
	cfg.IdentityBrokerHostedAS1 = hostedAS1Config(t, h, "https://127.0.0.1:8443/as1")
	trustHostedAS1ForSignIn(t, &cfg, h)
	cfg.IdentityBrokerHostedAS1.AS2.AS1AllowPrivateAddresses = false
	wantBuildRefused(t, cfg, nil, "private or loopback")
}

// offsetClock is wall time plus an offset a test sets. It is safe for
// concurrent use.
type offsetClock struct{ offset atomic.Int64 }

func (c *offsetClock) Now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

// Set moves the clock so it reads at.
func (c *offsetClock) Set(at time.Time) { c.offset.Store(int64(time.Until(at))) }

// TestBuildAppliesTheConfiguredClockSkew: the file's clock_skew reaches the
// broker's credential check, which accepts a credential until its exp plus
// the skew.
func TestBuildAppliesTheConfiguredClockSkew(t *testing.T) {
	clock := &offsetClock{}
	g := buildWithRealAS1(t, false, nil, func(cfg *Config) {
		cfg.IdentityBrokerAS1.Now = clock.Now
		raw, err := os.ReadFile(cfg.IdentityBrokerConfigFile)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		// A short credential lifetime keeps the moved clock well inside the
		// session's grant.
		doc["clock_skew"], doc["credential_lifetime"] = "45s", "10m"
		if raw, err = json.Marshal(doc); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.IdentityBrokerConfigFile, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	s, cred, _ := g.open(t)
	exp, ok := jwtClaims(t, cred.Value())["exp"].(float64)
	if !ok {
		t.Fatal("the agent credential has no exp")
	}
	verify := func() error {
		_, err := g.built.identityBrokerCore.VerifyCredential(t.Context(), identitybroker.VerifyCredentialRequest{SessionID: s.ID, Credential: cred})
		return err
	}
	clock.Set(time.Unix(int64(exp), 0).Add(44 * time.Second))
	if err := verify(); err != nil {
		t.Fatalf("VerifyCredential 44s past exp: %v, want it accepted within the 45s skew", err)
	}
	clock.Set(time.Unix(int64(exp), 0).Add(45 * time.Second))
	wantBrokerError(t, verify(), identitybroker.CodeUnauthenticated, identitybroker.ReasonSVIDExpired)
}

// TestHostedAS1AppliesTheConfiguredLifetimes builds the production path with
// the configuration file's lifetimes away from their defaults: the broker
// issues agent credentials of credential_lifetime, the hosted AS-1 issues a
// call's ID-JAGs of id_jag_lifetime, and the broker's client assertions at
// AS-2 last client_assertion_lifetime.
func TestHostedAS1AppliesTheConfiguredLifetimes(t *testing.T) {
	hb := buildWithHostedAS1Durations(t, embeddedEntry(gatewayTestServer), map[string]string{
		"id_jag_lifetime": "17s", "credential_lifetime": "10m", "client_assertion_lifetime": "23s",
	}, nil)
	g := hb.signIn(t)
	before := time.Now()
	s, cred, _ := g.open(t)
	after := time.Now()
	credExp, ok := jwtClaims(t, cred.Value())["exp"].(float64)
	if earliest, latest := before.Add(10*time.Minute-time.Second), after.Add(10*time.Minute); !ok ||
		time.Unix(int64(credExp), 0).Before(earliest) || time.Unix(int64(credExp), 0).After(latest) {
		t.Fatalf("agent credential exp = %v, want 10m after its issue", credExp)
	}
	// Alice is not signed in at AS-2, so AS-2 refuses the ID-JAG (see
	// TestHostedAS1IssuesTheGatewaysIDJAGs); only the redemptions are read.
	_, _ = g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
	redeemed := hb.as2.Requests()
	if len(redeemed) == 0 {
		t.Fatal("no redemption reached AS-2")
	}
	lifetime := func(token string) float64 {
		claims := jwtClaims(t, token)
		exp, okExp := claims["exp"].(float64)
		iat, okIat := claims["iat"].(float64)
		if !okExp || !okIat {
			t.Fatalf("claims %v lack exp or iat", claims)
		}
		return exp - iat
	}
	for i, r := range redeemed {
		if got := lifetime(r.Assertion); got != 17 {
			t.Errorf("redemption %d: ID-JAG lifetime %vs, want the file's 17s", i, got)
		}
		if got := lifetime(r.ClientAssertion); got != 23 {
			t.Errorf("redemption %d: client assertion lifetime %vs, want the file's 23s", i, got)
		}
	}
}

// TestHostedAS1CapsSessionsAtTheConfiguredMaximum: the hosted AS-1 caps the
// grant a session holds at id_jag_max_lifetime, so the broker session reaches
// its hard expiry then. With no clock skew, nothing ends it earlier. The
// broker's clock moves; AS-1 dates the grant's expiry from wall time during
// the open, truncated to whole seconds, so the session is checked open two
// seconds before the earliest expiry that allows and closed at the latest.
func TestHostedAS1CapsSessionsAtTheConfiguredMaximum(t *testing.T) {
	clock := &offsetClock{}
	hb := buildWithHostedAS1Durations(t, nil, map[string]string{"id_jag_max_lifetime": "1h", "clock_skew": "0s"}, clock.Now)
	g := hb.signIn(t)
	before := time.Now()
	s, _, _ := g.open(t)
	after := time.Now()
	find := func() (identitybroker.Session, bool) {
		found, ok, err := g.built.IdentityBroker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: s.HostSessionID})
		if err != nil {
			t.Fatalf("FindSession: %v", err)
		}
		return found, ok
	}
	clock.Set(before.Add(time.Hour - 2*time.Second))
	if found, ok := find(); !ok || found.ID != s.ID || !found.HoldsRefreshToken {
		t.Fatalf("FindSession just before the 1h hard expiry = %+v, %v; want the session, holding its grant", found, ok)
	}
	clock.Set(after.Add(time.Hour))
	if found, ok := find(); ok {
		t.Fatalf("FindSession at the 1h hard expiry = %+v, want none", found)
	}
}

// TestHostedAS1CapsScheduleGrantsAtTheConfiguredMaximum: the hosted AS-1
// caps a schedule's horizon at schedule_grant_max_lifetime, apart from
// id_jag_max_lifetime, so a setup asking for more gets that maximum.
func TestHostedAS1CapsScheduleGrantsAtTheConfiguredMaximum(t *testing.T) {
	hb := buildWithHostedAS1Durations(t, nil, map[string]string{"id_jag_max_lifetime": "1h", "schedule_grant_max_lifetime": "3h"}, nil)
	g := hb.signIn(t)
	before := time.Now()
	setup, err := g.built.IdentityBroker.BeginScheduleSetup(t.Context(), identitybroker.BeginScheduleSetupRequest{
		ScheduleID: "sch-nightly-7", Owner: g.owner(), AccessToken: g.access,
		Horizon: before.Add(24 * time.Hour), Definition: builtinMainRef(),
		Digest: identitybroker.ScheduleDigest{Version: "1", Value: "sha256-0f1e2d3c"},
	})
	after := time.Now()
	if err != nil {
		t.Fatalf("BeginScheduleSetup: %v", err)
	}
	if earliest, latest := before.Add(3*time.Hour).Truncate(time.Second), after.Add(3*time.Hour); setup.Horizon.Before(earliest) || setup.Horizon.After(latest) {
		t.Fatalf("horizon %v, want the configured 3h maximum after setup", setup.Horizon)
	}
}

// TestHostedAS1WithoutAScheduleGrantMaximumRefusesSetup: a hosted AS-1
// without schedule_grant_max_lifetime, the default, issues no schedule
// grants, and the broker refuses a setup before calling it.
func TestHostedAS1WithoutAScheduleGrantMaximumRefusesSetup(t *testing.T) {
	hb := buildWithHostedAS1(t, nil)
	g := hb.signIn(t)
	_, err := g.built.IdentityBroker.BeginScheduleSetup(t.Context(), identitybroker.BeginScheduleSetupRequest{
		ScheduleID: "sch-nightly-7", Owner: g.owner(), AccessToken: g.access,
		Horizon: time.Now().Add(24 * time.Hour), Definition: builtinMainRef(),
		Digest: identitybroker.ScheduleDigest{Version: "1", Value: "sha256-0f1e2d3c"},
	})
	wantBrokerError(t, err, identitybroker.CodeFailedPrecondition, "")
	// The token was not spent: it still opens a session holding a grant.
	g.open(t)
}

// hostedBuild is a Built hosting AS-1 at issuer, served on a loopback TLS
// listener so users can sign in there, with as2 in front of the identity
// broker's transport to AS-2.
type hostedBuild struct {
	h      *identityharness.Harness
	cfg    Config
	built  *Built
	issuer string
	as2    *identityharness.FaultTransport
}

// buildWithHostedAS1 builds the production path, the identity broker beside
// a hosted AS-1, with a protected calendar route and gateways, the broker's
// gateway entries. With an entry, the embedded gateway has a signing key;
// with one routing servers, AS-2 trusts the hosted AS-1 from AS-2's client
// settings (trustHostedAS1ForSignIn), which an entry routing servers
// requires, and no one is signed in at AS-2.
func buildWithHostedAS1(t *testing.T, gateways []identitybroker.GatewayEntry) *hostedBuild {
	t.Helper()
	return buildWithHostedAS1Durations(t, gateways, nil, nil)
}

// buildWithHostedAS1Durations is buildWithHostedAS1 with durations, the
// configuration file's duration fields by name, and now, the broker's clock
// when non-nil.
func buildWithHostedAS1Durations(t *testing.T, gateways []identitybroker.GatewayEntry, durations map[string]string, now func() time.Time) *hostedBuild {
	t.Helper()
	return buildWithHostedAS1Edited(t, gateways, durations, now, nil)
}

// buildWithHostedAS1Edited is buildWithHostedAS1Durations with edit, when
// set, applied to the configuration before the build.
func buildWithHostedAS1Edited(t *testing.T, gateways []identitybroker.GatewayEntry, durations map[string]string, now func() time.Time, edit func(*Config)) *hostedBuild {
	t.Helper()
	h := identityharness.New(t)
	// The issuer names the listener the hosted AS-1 is served on once built.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	hb := &hostedBuild{h: h, issuer: "https://" + ln.Addr().String() + "/as1"}
	hb.cfg = Config{
		UseMock: true, NoSoul: true, NoShell: true,
		IdentityBroker:           true,
		IdentityBrokerConfigFile: brokerconfigtest.Write(t, brokerconfigtest.Options{HostedAS1: true, Gateways: gateways, Durations: durations}).Path,
		IdentityBrokerHostedAS1:  hostedAS1Config(t, h, hb.issuer),
		identityBrokerNow:        now,
		MCPAuthority:             protectedBrokerAuthority(),
		identityBrokerAS2Transport: func(next http.RoundTripper) http.RoundTripper {
			hb.as2 = identityharness.NewFaultTransport(next, as2TestIssuer+"/oauth/token")
			return hb.as2
		},
	}
	if len(gateways) != 0 {
		hb.cfg.MCPAuthority = protectedBrokerAuthorityWithKey(t)
		if len(gateways[0].Servers) != 0 {
			trustHostedAS1ForSignIn(t, &hb.cfg, h)
		}
	}
	if edit != nil {
		edit(&hb.cfg)
	}
	hb.cfg = isolateConfig(t, hb.cfg)
	hb.built, err = Build(t.Context(), hb.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hb.built.Close)
	if (hb.as2 != nil) != (len(gateways) != 0) {
		t.Fatalf("startup set up AS-2: %v, want it exactly with a gateway entry", hb.as2 != nil)
	}
	ts := &httptest.Server{Listener: ln, Config: &http.Server{Handler: hb.built.IdentityBrokerHostedAS1.Handler, ReadHeaderTimeout: 10 * time.Second}}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return hb
}

// signIn signs Alice in at the hosted AS-1 and returns the build with her
// access token, for gatewayBuild's open and call.
func (hb *hostedBuild) signIn(t *testing.T) *gatewayBuild {
	t.Helper()
	access := as1servertest.SignInAt(t, hb.h, hb.issuer, as1servertest.SignIn{
		User:   identityharness.Alice,
		Client: as1server.PublicClient{ID: identityharness.DefaultClientID, RedirectURIs: []string{identityharness.DefaultRedirectURI}},
	})
	return &gatewayBuild{h: hb.h, built: hb.built, access: access, auditFile: hb.cfg.IdentityBrokerAuditFile}
}

// TestHostedAS1IssuesNoIDJAGsInProduction builds the hosted AS-1 path as
// production can, with an embedded gateway entry routing no servers or with
// no entry: the hosted AS-1 has no ID-JAG issuance (it refuses a verifier
// because no delegate client issues ID-JAGs, where one with issuance refuses
// only a second bind), and a call in a session holding a grant is denied
// without an ID-JAG or a redemption.
func TestHostedAS1IssuesNoIDJAGsInProduction(t *testing.T) {
	for name, gateways := range map[string][]identitybroker.GatewayEntry{
		"an entry routing no servers": embeddedEntry(),
		"no entry":                    nil,
	} {
		t.Run(name, func(t *testing.T) {
			hb := buildWithHostedAS1(t, gateways)
			wantBindRefused(t, hb.built, "no delegate client issues ID-JAGs")
			g := hb.signIn(t)
			s, cred, _ := g.open(t)
			_, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
			wantBrokerError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied)
			if jags := readAudit(t, g.auditFile, identitybroker.TypeIDJAG); len(jags) != 0 {
				t.Fatalf("ID-JAG events = %v, want none", jags)
			}
		})
	}
}

// TestHostedAS1IssuesIDJAGsOnlyForTheGatewayEntry asks the hosted AS-1, as
// the broker client, for ID-JAGs for an audience or resource the gateway
// entry does not name: AS-1 refuses each with invalid_target, and issues one
// for the entry's.
func TestHostedAS1IssuesIDJAGsOnlyForTheGatewayEntry(t *testing.T) {
	hb := buildWithHostedAS1(t, embeddedEntry(gatewayTestServer))
	_, cred, _ := hb.signIn(t).open(t)
	// A grant of Alice's own, from another sign-in, for the same agent.
	access := hb.signIn(t).access
	client, err := authserverclient.New(authserverclient.Config{
		Issuer: hb.issuer, TokenEndpoint: hb.built.identityBrokerHostedAS1Server.TokenEndpoint(),
		Assertions: hb.built.identityBrokerClient, HTTPClient: hb.built.IdentityBrokerHostedAS1.HTTPClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := client.Exchange(t.Context(), identitybroker.TokenExchange{SubjectToken: access, Grant: identitybroker.ExchangeGrant{
		Type: identitybroker.ExchangeGrantType, IssuableTokenTypes: []string{identitybroker.TokenTypeIDJAG},
	}})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	issue := func(audience, resource string) error {
		_, err := client.IssueIDJAG(t.Context(), identitybroker.IDJAGRequest{
			SubjectToken: grant.RefreshToken, ActorToken: cred, Audience: audience, Resource: resource,
		})
		return err
	}
	for name, target := range map[string][2]string{
		"another audience": {"https://other.example/v1/mcp/broker", as2TestIssuer + "/mcp"},
		"another resource": {as2TestIssuer, as2TestIssuer + "/other-mcp"},
	} {
		var refusal *identitybroker.ServerRefusal
		if err := issue(target[0], target[1]); !errors.As(err, &refusal) || refusal.Code != "invalid_target" {
			t.Errorf("%s: IssueIDJAG = %v, want invalid_target", name, err)
		}
	}
	if err := issue(as2TestIssuer, as2TestIssuer+"/mcp"); err != nil {
		t.Fatalf("IssueIDJAG for the entry's AS-2 and resource: %v", err)
	}
}

// TestDeriveEmbeddedGateway derives the embedded gateway an embedded gateway
// entry must describe only for a bundled broker with an OAuth route and a
// callback URL AS-2 can be set up for.
func TestDeriveEmbeddedGateway(t *testing.T) {
	protected, _ := protectedBrokerAuthority().Broker()
	protected.Routes = append(protected.Routes, permconfig.MCPServerProfile{Name: "docs", URL: "https://docs.example/mcp", Auth: permconfig.MCPAuthProfile{Mode: "none"}})
	want := &embeddedGateway{Issuer: as2TestIssuer, TokenEndpoint: as2TestIssuer + "/oauth/token", Resource: as2TestIssuer + "/mcp", Routes: []string{"calendar"}}
	if got := deriveEmbeddedGateway(Config{}, protected, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("embedded gateway = %+v, want %+v", got, want)
	}
	httpCallback := protected
	httpCallback.CallbackURL = "http://broker.example/oauth/callback"
	anonymousOnly := protected
	anonymousOnly.Routes = protected.Routes[1:]
	configured := Config{}
	configured.MCPBrokerCaller = unusedBrokerCaller
	for name, tc := range map[string]struct {
		cfg         Config
		declaration mcpauthority.BrokerConfig
		selected    bool
	}{
		"global authority":   {Config{}, protected, false},
		"no routes":          {Config{}, mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL}, true},
		"no OAuth route":     {Config{}, anonymousOnly, true},
		"configured broker":  {configured, protected, true},
		"non-HTTPS callback": {Config{}, httpCallback, true},
	} {
		if got := deriveEmbeddedGateway(tc.cfg, tc.declaration, tc.selected); got != nil {
			t.Errorf("%s: embedded gateway = %+v, want none", name, got)
		}
	}
}

// wantBindRefused fails t unless the built hosted AS-1 refuses another
// verifier for the reason want: "no delegate client issues ID-JAGs" when it
// has no ID-JAG issuance, "already bound" when startup bound its check.
func wantBindRefused(t *testing.T, built *Built, want string) {
	t.Helper()
	err := built.identityBrokerHostedAS1Server.UseCredentialVerifier(built.identityBrokerCore)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("hosted AS-1 UseCredentialVerifier = %v, want refused as %q", err, want)
	}
}

// failingActorTokens is an AS-1 actor-token check that refuses every
// verifier.
type failingActorTokens struct{ calls int }

var errActorTokensRefused = errors.New("actor-token check refused the verifier")

func (f *failingActorTokens) UseCredentialVerifier(identitybroker.CredentialVerifier) error {
	f.calls++
	return errActorTokensRefused
}

// TestBuildFailsWhenAS1sActorTokenCheckCannotBind shows startup fails when
// AS-1's actor-token check refuses the built broker's verifier, as the real
// AS-1 does when bound twice.
func TestBuildFailsWhenAS1sActorTokenCheckCannotBind(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		check := &failingActorTokens{}
		as1 := unusedAS1("https://as1.example")
		as1.ActorTokens = check
		built, err := buildIsolated(t, t.Context(), Config{UseMock: true, NoSoul: true, NoShell: true, IdentityBroker: true, IdentityBrokerConfigFile: testBrokerConfigFile(t), IdentityBrokerAS1: as1})
		if err == nil {
			built.Close()
			t.Fatal("Build succeeded with an actor-token check that refuses the verifier")
		}
		if !errors.Is(err, errActorTokensRefused) || check.calls != 1 {
			t.Fatalf("Build error = %v after %d binds, want %v from one", err, check.calls, errActorTokensRefused)
		}
	})
	t.Run("already bound", func(t *testing.T) {
		a := as1servertest.Start(t, identityharness.New(t), as1servertest.IssueIDJAGs(brokerconfigtest.TrustDomain, as2TestIssuer, as2TestIssuer+"/mcp"))
		cfg := Config{UseMock: true, NoSoul: true, NoShell: true, IdentityBroker: true, IdentityBrokerConfigFile: brokerconfigtest.Write(t, brokerconfigtest.Options{BrokerClientKey: a.Key}).Path,
			IdentityBrokerAS1: &IdentityBrokerAS1{Issuer: a.Issuer(), TokenEndpoint: a.Server.TokenEndpoint(), HTTPClient: a.HTTPClient(), ActorTokens: a.Server}}
		built, err := buildIsolated(t, t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		built.Close()
		if built, err = buildIsolated(t, t.Context(), cfg); err == nil {
			built.Close()
			t.Fatal("a second Build bound AS-1's actor-token check again")
		}
		// Only the bind, not another startup step, may be what failed.
		if !strings.Contains(err.Error(), "bind AS-1's actor-token check") || !strings.Contains(err.Error(), "already bound") {
			t.Fatalf("second Build error = %v, want the bind refused as already bound", err)
		}
	})
}

// TestBuildMCPBrokerRefusesAS2OtherThanTheEntry shows the bundled MCP broker
// refuses to start when the AS-2 it set up is not the one the identity
// broker's gateway entry names, the check after startup's own.
func TestBuildMCPBrokerRefusesAS2OtherThanTheEntry(t *testing.T) {
	keySet := brokerconfigtest.WriteKeySet(t, filepath.Join(t.TempDir(), "jwks.json"), newBrokerClientKey(t))
	declaration, _ := protectedBrokerAuthorityWithKey(t).Broker()
	for name, tc := range map[string]struct {
		edit  func(*identitybroker.GatewayEntry)
		field string
	}{
		"another issuer":         {func(e *identitybroker.GatewayEntry) { e.AS2Issuer = "https://other.example/v1/mcp/broker" }, "its issuer"},
		"another token endpoint": {func(e *identitybroker.GatewayEntry) { e.TokenEndpoint = as2TestIssuer + "/token" }, "its token endpoint"},
		"another resource":       {func(e *identitybroker.GatewayEntry) { e.Resource = "https://other.example/mcp" }, "its resource"},
	} {
		t.Run(name, func(t *testing.T) {
			entry := embeddedEntry()[0]
			tc.edit(&entry)
			parts, err := buildMCPBroker(t.Context(), Config{}, declaration, nil, mcpBrokerIdentity{clientKeySetFile: keySet, entry: &entry})
			if err == nil {
				parts.close()
				t.Fatal("buildMCPBroker set up an AS-2 the gateway entry does not name")
			}
			// The error names the field that differs, as startup's check does.
			if !errors.Is(err, errAS2IsNotTheEntry) || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("buildMCPBroker error = %v, want %v naming %q", err, errAS2IsNotTheEntry, tc.field)
			}
		})
	}
	entry := embeddedEntry()[0]
	parts, err := buildMCPBroker(t.Context(), Config{}, declaration, nil, mcpBrokerIdentity{clientKeySetFile: keySet, entry: &entry})
	if err != nil {
		t.Fatalf("buildMCPBroker with the matching entry: %v", err)
	}
	parts.close()
}

// TestBuildMCPBrokerRefusesAS2SigningWithABrokerKey shows the bundled MCP
// broker refuses to start when AS-2 loaded a signing key that is one of the
// identity broker's keys, the check after startup's own: startup read the
// key files once, and AS-2 reads them again, so a file changed in between
// is caught here.
func TestBuildMCPBrokerRefusesAS2SigningWithABrokerKey(t *testing.T) {
	keySet := brokerconfigtest.WriteKeySet(t, filepath.Join(t.TempDir(), "jwks.json"), newBrokerClientKey(t))
	declaration, _ := protectedBrokerAuthority().Broker()
	key := brokerconfigtest.NewKey(t)
	declaration.SigningKeyFile = writeAS2Key(t, key)
	entry := embeddedEntry()[0]
	identity := mcpBrokerIdentity{clientKeySetFile: keySet, entry: &entry, brokerKeys: []crypto.PublicKey{&newBrokerClientKey(t).PublicKey, &key.PublicKey}}
	parts, err := buildMCPBroker(t.Context(), Config{}, declaration, nil, identity)
	if err == nil {
		parts.close()
		t.Fatal("buildMCPBroker set up an AS-2 signing with an identity broker key")
	}
	if !errors.Is(err, errAS2SigningKeyIsABrokerKey) {
		t.Fatalf("buildMCPBroker error = %v, want %v", err, errAS2SigningKeyIsABrokerKey)
	}
	identity.brokerKeys = identity.brokerKeys[:1]
	parts, err = buildMCPBroker(t.Context(), Config{}, declaration, nil, identity)
	if err != nil {
		t.Fatalf("buildMCPBroker with a signing key no broker role holds: %v", err)
	}
	parts.close()
}

// uncomparableKey is a public key type without an Equal method.
type uncomparableKey struct{}

// TestCheckAS2KeysAreNotBrokerKeysFailsClosed refuses an AS-2 key it cannot
// compare with the identity broker's keys rather than skipping it.
func TestCheckAS2KeysAreNotBrokerKeysFailsClosed(t *testing.T) {
	broker := []crypto.PublicKey{&newBrokerClientKey(t).PublicKey}
	if err := checkAS2KeysAreNotBrokerKeys([]crypto.PublicKey{uncomparableKey{}}, broker); err == nil {
		t.Fatal("checkAS2KeysAreNotBrokerKeys accepted a key it cannot compare")
	}
	if err := checkAS2KeysAreNotBrokerKeys([]crypto.PublicKey{&newBrokerClientKey(t).PublicKey}, broker); err != nil {
		t.Fatalf("checkAS2KeysAreNotBrokerKeys with a distinct key = %v", err)
	}
}

// resourceGateway is a Gateway with a given endpoint and resource.
type resourceGateway struct{ endpoint, resource string }

func (g resourceGateway) Endpoint() string                        { return g.endpoint }
func (g resourceGateway) Resource() string                        { return g.resource }
func (resourceGateway) HTTPClient() *http.Client                  { return http.DefaultClient }
func (resourceGateway) ConnectOrigin() string                     { return "" }
func (resourceGateway) Route(b, n string) (string, string, error) { return b, n, nil }
func (resourceGateway) ListTools(context.Context, string, identitybroker.Token) ([]mcpbroker.GatewayTool, error) {
	return nil, nil
}

// TestCheckGatewayResource refuses a gateway whose resource, not endpoint, is
// other than AS-2's resource.
func TestCheckGatewayResource(t *testing.T) {
	const resource = as2TestIssuer + "/mcp"
	as2 := &mcpbroker.AS2{Issuer: as2TestIssuer, Resource: resource}
	for name, tc := range map[string]struct {
		gateway mcpbroker.Gateway
		as2     *mcpbroker.AS2
		want    error
	}{
		"no gateway":             {nil, nil, nil},
		"resource is AS-2's":     {resourceGateway{resource, resource}, as2, nil},
		"endpoint other than it": {resourceGateway{"https://vmcp.internal:8443/mcp", resource}, as2, nil},
		"another resource":       {resourceGateway{resource, "https://other.example/mcp"}, as2, errGatewayIsNotAS2Resource},
		"no AS-2":                {resourceGateway{resource, resource}, nil, errGatewayIsNotAS2Resource},
	} {
		if err := checkGatewayResource(tc.gateway, tc.as2); !errors.Is(err, tc.want) {
			t.Errorf("%s: checkGatewayResource = %v, want %v", name, err, tc.want)
		}
	}
}

// TestGatewayCallsFollowALoadedDefinitionsCeiling shows the ceiling the
// loader resolves from a definition's files bounds the calls of a helper
// running it, through the real build: the definition references the calendar
// server and excludes one of its tools, so the helper may call the server's
// other tool, and is refused the excluded one and a server it does not
// reference, before the broker asks AS-1 for an ID-JAG.
func TestGatewayCallsFollowALoadedDefinitionsCeiling(t *testing.T) {
	const github = "github"
	dir := t.TempDir()
	def := "---\nname: scheduler\ndescription: Reads calendars.\nmcpServers: [calendar]\ndisallowedTools: [mcp__calendar__echo]\n---\nRead the calendar.\n"
	if err := os.WriteFile(filepath.Join(dir, "scheduler.md"), []byte(def), 0o600); err != nil {
		t.Fatal(err)
	}
	servers := []string{gatewayTestServer, github}
	g := buildWithRealAS1(t, true, embeddedEntry(servers...), func(cfg *Config) {
		cfg.AgentsDirs = []string{dir}
		// The entry's servers must be OAuth routes of the MCP broker.
		cfg.MCPAuthority = mcpauthority.NewBroker(mcpauthority.BrokerConfig{
			CallbackURL:    brokerTestCallbackURL,
			Routes:         []permconfig.MCPServerProfile{protectedToolHiveRoute(gatewayTestServer), protectedToolHiveRoute(github)},
			SigningKeyFile: writeAS2Key(t, brokerconfigtest.NewKey(t)),
		})
	})

	// The reference the broker holds for the definition, through the loader
	// startup used.
	records, err := loadIdentityBrokerDefinitions(t.Context(), Config{AgentsDirs: []string{dir}, Diagnostics: port.NopDiagnostics{}}, servers)
	if err != nil {
		t.Fatalf("loadIdentityBrokerDefinitions: %v", err)
	}
	var ref identitybroker.DefinitionRef
	for _, rec := range records {
		if rec.Ref.Source == identitybroker.SourceGlobal && rec.Ref.Name == "scheduler" {
			ref = rec.Ref
		}
	}
	if ref == (identitybroker.DefinitionRef{}) {
		t.Fatalf("the loader returned no global/scheduler record in %+v", definitionRefs(records))
	}
	if _, ok := g.built.identityBrokerCore.Definition(ref); !ok {
		t.Fatalf("the built broker did not load %+v", ref)
	}

	s, _, _ := g.open(t)
	main, err := g.built.IdentityBroker.RegisterAgent(t.Context(), identitybroker.RegisterAgentRequest{
		SessionID: s.ID, HostSessionID: s.HostSessionID, Owner: s.Owner, Incarnation: s.Incarnation,
		Definition: builtinMainRef(),
	})
	if err != nil {
		t.Fatalf("registering the main agent again: %v", err)
	}
	helper, err := g.built.IdentityBroker.RegisterAgent(t.Context(), identitybroker.RegisterAgentRequest{
		SessionID: s.ID, HostSessionID: "hostS42-helper", Owner: s.Owner, Incarnation: string(session.NewIncarnationID()),
		Definition: ref, Parent: main.Agent, ParentHostSessionID: s.HostSessionID,
	})
	if err != nil {
		t.Fatalf("RegisterAgent(helper): %v", err)
	}
	// The main agent's run delegates to the helper's, which then calls
	// under that delegation.
	if err := g.built.IdentityBroker.ReportDelegation(t.Context(), identitybroker.ReportDelegationRequest{
		SessionID: s.ID, DelegationID: "D1", DelegatingRun: "R42", DelegatingAgent: main.Agent,
		ReceivingRun: "R43", ReceivingAgent: helper.Agent, Owner: s.Owner,
	}); err != nil {
		t.Fatalf("ReportDelegation: %v", err)
	}
	call := func(op, server, name string) (identitybroker.Authorization, error) {
		req := g.call(s, helper.Credential)
		req.OperationID, req.Server, req.Tool = op, server, server+"."+name
		req.RunID, req.DelegationID = "R43", "D1"
		return g.built.IdentityBroker.AuthorizeCall(t.Context(), req)
	}

	for _, tc := range []struct{ op, server, name string }{
		{"op-excluded", gatewayTestServer, "echo"},
		{"op-unreferenced", github, "list_issues"},
	} {
		_, err := call(tc.op, tc.server, tc.name)
		wantBrokerError(t, err, identitybroker.CodePermissionDenied, "")
		if n := g.as1.Count(identityharness.KindIDJAG); n != 0 {
			t.Fatalf("%s.%s sent %d ID-JAG exchanges, want none", tc.server, tc.name, n)
		}
	}
	if _, err := call("op-allowed", gatewayTestServer, "lookup"); err != nil {
		t.Fatalf("calendar.lookup: %v", err)
	}
	if n := g.as1.Count(identityharness.KindIDJAG); n != 1 {
		t.Fatalf("sent %d ID-JAG exchanges, want 1 for the allowed call", n)
	}
}
