package identitybroker_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
)

var (
	testWorkload = identitybroker.Workload{Name: "system:serviceaccount:mecatl:mecak8s"}
	testOwner    = identitybroker.Owner{Issuer: "https://login.example.com", Subject: "alice-204"}
)

// newBroker returns a broker with its own signing key and opts.
func newBroker(t *testing.T, opts ...identitybroker.Option) *identitybroker.Broker {
	t.Helper()
	return newBrokerWithSkew(t, identitybroker.ClockSkew, opts...)
}

// newBrokerWithSkew is newBroker with clock skew skew.
func newBrokerWithSkew(t *testing.T, skew time.Duration, opts ...identitybroker.Option) *identitybroker.Broker {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("test key: %v", err)
	}
	b, err := identitybroker.New(identitybroker.Config{
		TrustDomain:        "agents.example.com",
		Audience:           "https://broker.example.com",
		CredentialLifetime: 5 * time.Minute,
		ClockSkew:          skew,
	}, conformance.Definitions(), key, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return b
}

func openSession(t *testing.T, b *identitybroker.Broker) identitybroker.Session {
	t.Helper()
	s, err := b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
		HostSessionID: "hostS42",
		Incarnation:   "inc_abcdefghijklmnopqrstuvwxya",
		Owner:         testOwner,
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	return s
}

func TestBrokerPassesContract(t *testing.T) {
	conformance.Run(t, func(t *testing.T, now func() time.Time) conformance.Implementation {
		b := newBroker(t)
		identitybroker.SetClock(b, now)
		return b
	})
}

func TestBrokerSessionIDsDoNotRepeatAcrossRestarts(t *testing.T) {
	// A fresh Broker stands in for a restarted process with no memory of
	// earlier IDs; sequential IDs would repeat here.
	seen := map[string]bool{}
	for range 3 {
		id := openSession(t, newBroker(t)).ID
		if seen[id] {
			t.Fatalf("a restarted broker reissued broker session ID %q", id)
		}
		seen[id] = true
	}
}

func TestAgentIDIsNotDerivedFromTheIncarnation(t *testing.T) {
	// A fresh Broker stands in for another process: an ag_ identifier derived
	// from the incarnation, or constant, would repeat here.
	agentID := func() string {
		b := newBroker(t)
		s := openSession(t, b)
		reg, err := b.RegisterAgent(context.Background(), testWorkload, identitybroker.RegisterAgentRequest{
			SessionID: s.ID, HostSessionID: s.HostSessionID, Owner: s.Owner, Incarnation: s.Incarnation,
			Definition: conformance.MainDefinition,
		})
		if err != nil {
			t.Fatalf("RegisterAgent: %v", err)
		}
		got, err := b.VerifyCredential(context.Background(), identitybroker.VerifyCredentialRequest{SessionID: s.ID, Credential: reg.Credential})
		if err != nil {
			t.Fatalf("VerifyCredential: %v", err)
		}
		if want := "spiffe://agents.example.com/agent/" + got.AgentID; got.ActorID != want || got.Agent != reg.Agent || reg.Agent.Subject != want {
			t.Fatalf("actor ID %q and agent %+v, want both %q in the configured trust domain", got.ActorID, reg.Agent, want)
		}
		return got.AgentID
	}
	if a, b := agentID(), agentID(); a == b {
		t.Fatalf("two brokers share the ag_ identifier %q", a)
	}
}

func TestBrokerAuthorizeCallWithoutAGrantIsNoGrant(t *testing.T) {
	b := newBroker(t)
	s := openSession(t, b)
	got, err := b.AuthorizeCall(context.Background(), testWorkload, callRequest(s.ID, identitybroker.NewToken("credential")))
	if !errors.Is(err, identitybroker.ReasonError(identitybroker.ReasonNoGrant, "")) {
		t.Fatalf("AuthorizeCall error = %v, want FAILED_PRECONDITION no_grant", err)
	}
	if !got.GatewayToken.IsZero() {
		t.Fatal("a refused AuthorizeCall returned a gateway token")
	}
}

// callRequest is a well-formed tools/call request in session id with
// credential.
func callRequest(id string, credential identitybroker.Token) identitybroker.AuthorizeCallRequest {
	return identitybroker.AuthorizeCallRequest{
		SessionID: id, Credential: credential, OperationID: "op-1", RunID: "R42", RunOwner: testOwner,
		Method: identitybroker.MethodToolsCall, Server: "github", Tool: "github.pull_request_read",
		ArgumentsSHA256: strings.Repeat("ab", 32), ToolCallID: "toolu_1",
	}
}
