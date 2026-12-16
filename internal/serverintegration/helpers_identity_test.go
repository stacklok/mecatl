package serverintegration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/adapter/server/servertest"
)

// These helpers are copies of the server tests' helpers of the same names,
// which the server's own tests keep using. newRecordingBroker is not a full
// copy: it returns the real in-process identity broker without the server
// tests' recording wrapper, which the moved tests never read.

var brokerAlice = &session.Principal{Issuer: "https://login.example.com", Subject: "alice-204", GrantType: session.GrantTypeUser}

// newRecordingBroker returns the real identity broker, in process, so these
// tests exercise the implementation mecak8s runs.
func newRecordingBroker(opts ...identitybroker.Option) identitybroker.Service {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	core, err := identitybroker.New(identitybroker.Config{
		TrustDomain:        "agents.example.com",
		Audience:           "https://broker.example.com",
		CredentialLifetime: 5 * time.Minute,
	}, conformance.Definitions(), key, opts...)
	if err != nil {
		panic(err)
	}
	return identitybroker.NewInProcess(identitybroker.UnverifiedAuthenticator{Name: "mecak8s-test"}, core)
}

func newIdentityBrokerService(t *testing.T, broker identitybroker.Service, llm *mockllm.Provider, configure ...func(*server.Config)) *server.Service {
	t.Helper()
	store := memstore.New()
	eng := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:   "test-model",
		Store:   store,
	})
	cfg := server.Config{
		Engine:         eng,
		Store:          store,
		IdentityBroker: broker, IdentityDefinitions: conformance.DefinitionRefs(),
		Now: func() time.Time { return time.Unix(0, 0) },
	}
	for _, f := range configure {
		f(&cfg)
	}
	svc, err := servertest.NewPlacementTestService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}

func aliceContext(t *testing.T) context.Context {
	return session.WithPrincipal(t.Context(), brokerAlice)
}

// lostDeleteStore deletes a session but reports it as already gone, as a
// delete whose response was lost and then retried would.
type lostDeleteStore struct{ *memstore.Store }

func (s lostDeleteStore) Delete(ctx context.Context, id session.SessionID) error {
	if err := s.Store.Delete(ctx, id); err != nil {
		return err
	}
	return port.ErrSessionNotFound
}

func withLostDeletes(cfg *server.Config) {
	cfg.Store = lostDeleteStore{Store: cfg.Store.(*memstore.Store)}
}

type recordingDiagnostics struct {
	mu      sync.Mutex
	entries []string
}

func (d *recordingDiagnostics) Log(_ context.Context, _ port.Level, msg string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = append(d.entries, fmt.Sprint(append([]any{msg}, args...)...))
}

func (d *recordingDiagnostics) With(...any) port.Diagnostics { return d }

func (d *recordingDiagnostics) contains(text string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.ContainsFunc(d.entries, func(entry string) bool { return strings.Contains(entry, text) })
}
