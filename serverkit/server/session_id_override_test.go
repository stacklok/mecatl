package server_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

// TestCreateSessionWithSessionIDOverride: a caller passing WithSessionID mints
// the session under that id (the override wins over the Service's NewID). Pins
// the scheduler fire path: it passes a "sched--"
// id and the persisted session carries it.
func TestCreateSessionWithSessionIDOverride(t *testing.T) {
	svc := newService(t, mockllm.New(mockllm.TextTurn("ok")), nil)

	const want = "sched--nightly-20260713-010203-deadbeef"
	sess, err := svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault,
		server.WithSessionID(session.SessionID(want)),
	)
	if err != nil {
		t.Fatalf("CreateSessionWithProfile WithSessionID: %v", err)
	}
	if string(sess.ID) != want {
		t.Errorf("session id = %q, want the override %q", sess.ID, want)
	}
	// The override id is persisted: a GetSession returns the same id.
	loaded, err := svc.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if string(loaded.ID) != want {
		t.Errorf("loaded id = %q, want %q", loaded.ID, want)
	}
}

// TestCreateSessionWithSessionIDNoOverrideIsByteIdentical: with no
// WithSessionID option, the Service's NewID generator mints the id.
func TestCreateSessionWithSessionIDNoOverrideIsByteIdentical(t *testing.T) {
	var newIDCalls atomic.Int32
	shared := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.TextTurn("ok")),
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: shared,
		Store:  memstore.New(),

		Now: func() time.Time { return time.Unix(0, 0) },
		NewID: func() session.SessionID {
			newIDCalls.Add(1)
			return "generated-abc"
		},
		DefaultCapabilities: mockllm.New().Capabilities(),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	sess, err := svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault,
	)
	if err != nil {
		t.Fatalf("CreateSessionWithProfile (no opts): %v", err)
	}
	if string(sess.ID) != "generated-abc" {
		t.Errorf("session id = %q, want the generated id", sess.ID)
	}
	if newIDCalls.Load() != 1 {
		t.Errorf("NewID called %d times, want 1", newIDCalls.Load())
	}
}

func TestGeneratedSessionIDCollisionDoesNotOverwriteForeignSnapshot(t *testing.T) {
	store := memstore.New()
	bob := session.Principal{Issuer: "https://issuer.example", Subject: "bob"}
	winner := session.New("forced-collision", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/bob", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := winner.RestoreLabels(&bob, session.Authority{}); err != nil {
		t.Fatalf("RestoreLabels(winner): %v", err)
	}
	if err := winner.SeedHistory([]session.Message{session.NewUserMessage("BOB_HISTORY")}); err != nil {
		t.Fatalf("SeedHistory(winner): %v", err)
	}
	if err := store.Save(context.Background(), winner); err != nil {
		t.Fatalf("Save(winner): %v", err)
	}

	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: shared, Store: store, OwnershipEnforced: true,

		Now: func() time.Time { return time.Unix(2, 0) }, NewID: func() session.SessionID { return "forced-collision" },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	_, err = svc.CreateSession(session.WithPrincipal(context.Background(), &alice), session.ModeDefault, session.Limits{})
	if !errors.Is(err, port.ErrSessionAlreadyExists) {
		t.Fatalf("CreateSession(collision) = %v, want ErrSessionAlreadyExists", err)
	}
	got, err := store.Load(context.Background(), "forced-collision")
	if err != nil {
		t.Fatalf("Load(winner): %v", err)
	}
	if got.Owner == nil || !got.Owner.SameIdentity(&bob) || got.EnvironmentRef.ID != "/bob" || len(got.Conversation.Messages) != 1 {
		t.Fatalf("foreign winner was changed: owner=%+v workspace=%q history=%+v", got.Owner, got.EnvironmentRef.ID, got.Conversation.Messages)
	}
}

func TestOwnershipServiceCannotCreateWithoutAtomicStoreCapability(t *testing.T) {
	legacy := &saveLoadOnlyStore{inner: memstore.New()}
	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	// NewService refuses the configuration, so a host learns of the mistake at
	// startup and not from its first create.
	svc, err := newPlacementTestService(server.Config{
		Engine: shared, Store: legacy, OwnershipEnforced: true,

		NewID: func() session.SessionID { return "must-not-upsert" },
	})
	if !errors.Is(err, server.ErrConfig) || !strings.Contains(err.Error(), "atomic create") {
		t.Fatalf("NewService(save-only ownership store) = %v, want ErrConfig naming atomic create", err)
	}
	if svc != nil {
		t.Fatalf("NewService(save-only ownership store) returned a service with error %v", err)
	}
	if _, err := legacy.Load(context.Background(), "must-not-upsert"); !errors.Is(err, port.ErrSessionNotFound) {
		t.Fatalf("save-only store was mutated: %v", err)
	}
}

func TestOwnershipServiceAcceptsAtomicCreateStore(t *testing.T) {
	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	svc, err := newPlacementTestService(server.Config{Engine: shared, Store: memstore.New(), OwnershipEnforced: true})
	if err != nil {
		t.Fatalf("NewService(memstore, ownership) = %v, want nil", err)
	}
	t.Cleanup(svc.Close)
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	if _, err := svc.CreateSession(session.WithPrincipal(context.Background(), &alice), session.ModeDefault, session.Limits{}); err != nil {
		t.Fatalf("CreateSession(memstore, ownership): %v", err)
	}
}

// With ownership enforced a session nobody owns is unreachable, so a
// CreateSession API request (gRPC or HTTP) without a verified principal is
// refused (ErrFailedPrecondition: gRPC FailedPrecondition, HTTP 412) instead of
// saving one.
func TestOwnershipServiceRefusesWireCreateWithoutPrincipal(t *testing.T) {
	store := memstore.New()
	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: shared, Store: store, OwnershipEnforced: true,
		NewID: func() session.SessionID { return "ownerless" },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	_, err = server.NewHarnessServer(svc).CreateSession(context.Background(), &mecatlv1.CreateSessionRequest{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "verified caller principal") {
		t.Fatalf("gRPC CreateSession(no principal, ownership) = %v, want FailedPrecondition naming the principal", err)
	}
	rec := httptest.NewRecorder()
	server.NewHTTPHandler(svc).ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/sessions", strings.NewReader(`{}`)))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("HTTP create(no principal, ownership) = %d %s, want 412", rec.Code, rec.Body.String())
	}
	if _, err := store.Load(context.Background(), "ownerless"); !errors.Is(err, port.ErrSessionNotFound) {
		t.Fatalf("refused ownerless create saved a session: %v", err)
	}
	// The handlers refuse before reading the body or validating the request: an
	// invalid body still gets 412 and is never read, and a request with unknown
	// fields gets FailedPrecondition, not InvalidArgument.
	body := &readCounter{r: strings.NewReader("not json")}
	rec = httptest.NewRecorder()
	server.NewHTTPHandler(svc).ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/sessions", body))
	if rec.Code != http.StatusPreconditionFailed || body.reads != 0 {
		t.Fatalf("HTTP create(no principal, invalid body) = %d after %d body reads, want 412 before any read", rec.Code, body.reads)
	}
	unknown := &mecatlv1.CreateSessionRequest{}
	unknown.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 1000, protowire.VarintType), 1))
	if _, err := server.NewHarnessServer(svc).CreateSession(context.Background(), unknown); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("gRPC CreateSession(no principal, unknown fields) = %v, want FailedPrecondition", err)
	}
	// A caller with a principal creates as before.
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice", GrantType: session.GrantTypeUser}
	if _, err := server.NewHarnessServer(svc).CreateSession(session.WithPrincipal(context.Background(), &alice), &mecatlv1.CreateSessionRequest{}); err != nil {
		t.Fatalf("gRPC CreateSession(alice, ownership): %v", err)
	}
}

// readCounter counts the reads of a request body.
type readCounter struct {
	r     io.Reader
	reads int
}

func (c *readCounter) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

// The refusal lives in the shared create path, so it covers in-process callers
// too (the ACP adapter creates without a principal): only an explicit
// WithOwner(nil), as a scheduled fire of an ownerless schedule passes, still
// creates an ownerless session under ownership.
func TestOwnershipServiceOwnerlessCreateNeedsExplicitWithOwner(t *testing.T) {
	store := memstore.New()
	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	svc, err := newPlacementTestService(server.Config{Engine: shared, Store: store, OwnershipEnforced: true})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)

	system := session.Principal{Issuer: "mecatl:internal", Subject: "scheduler", GrantType: session.GrantTypeSystem}
	sess, err := svc.CreateSessionWithProfile(session.WithPrincipal(context.Background(), &system), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("sched--ownerless"), server.WithOwner(nil))
	if err != nil {
		t.Fatalf("WithOwner(nil) create under ownership: %v", err)
	}
	if sess.Owner != nil {
		t.Fatalf("WithOwner(nil) create stamped owner %+v, want ownerless", sess.Owner)
	}
	if _, err := store.Load(context.Background(), sess.ID); err != nil {
		t.Fatalf("WithOwner(nil) create did not save the session: %v", err)
	}

	_, err = svc.CreateSessionWithProfile(context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("in-process-ownerless"))
	if !errors.Is(err, server.ErrFailedPrecondition) || !strings.Contains(err.Error(), "verified caller principal") {
		t.Fatalf("in-process create(no principal, no WithOwner, ownership) = %v, want ErrFailedPrecondition naming the principal", err)
	}
	if _, err := store.Load(context.Background(), "in-process-ownerless"); !errors.Is(err, port.ErrSessionNotFound) {
		t.Fatalf("refused in-process ownerless create saved a session: %v", err)
	}
}

func TestForkDestinationCollisionDoesNotOverwriteForeignSnapshot(t *testing.T) {
	store := memstore.New()
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	bob := session.Principal{Issuer: "https://issuer.example", Subject: "bob"}
	source := session.New("source", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/alice", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := source.RestoreLabels(&alice, session.Authority{}); err != nil {
		t.Fatalf("RestoreLabels(source): %v", err)
	}
	destination := session.New("forced-fork-destination", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/bob", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := destination.RestoreLabels(&bob, session.Authority{}); err != nil {
		t.Fatalf("RestoreLabels(destination): %v", err)
	}
	if err := destination.SeedHistory([]session.Message{session.NewUserMessage("BOB_FORK_DESTINATION")}); err != nil {
		t.Fatalf("SeedHistory(destination): %v", err)
	}
	if err := store.Save(context.Background(), source); err != nil {
		t.Fatalf("Save(source): %v", err)
	}
	if err := store.Save(context.Background(), destination); err != nil {
		t.Fatalf("Save(destination): %v", err)
	}

	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: shared, Store: store, OwnershipEnforced: true, SharedEngineRoot: "/alice",

		Now: func() time.Time { return time.Unix(2, 0) }, NewID: func() session.SessionID { return destination.ID },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := forkSession(svc, session.WithPrincipal(context.Background(), &alice), source.ID, "", ""); !errors.Is(err, port.ErrSessionAlreadyExists) {
		t.Fatalf("ForkSession(collision) = %v, want ErrSessionAlreadyExists", err)
	}
	got, err := store.Load(context.Background(), destination.ID)
	if err != nil {
		t.Fatalf("Load(destination): %v", err)
	}
	if got.Owner == nil || !got.Owner.SameIdentity(&bob) || got.EnvironmentRef.ID != "/bob" || !strings.Contains(got.Conversation.Messages[0].Text, "BOB_FORK_DESTINATION") {
		t.Fatalf("foreign fork destination changed: owner=%+v workspace=%q history=%+v", got.Owner, got.EnvironmentRef.ID, got.Conversation.Messages)
	}
}

func TestExplicitCreateRetryRejectsDifferentSessionTaxonomy(t *testing.T) {
	store := memstore.New()
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	const id session.SessionID = "taxonomy-collision"
	existing := session.New(id, session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := existing.RestoreLabels(&alice, session.Authority{}); err != nil {
		t.Fatalf("RestoreLabels(existing): %v", err)
	}
	rel := session.SessionRelationship{ScheduleName: "nightly", OriginSessionID: "origin"}
	if err := existing.RestoreSessionMetadata(session.SessionKindScheduled, rel); err != nil {
		t.Fatalf("RestoreSessionMetadata(existing): %v", err)
	}
	if err := store.Save(context.Background(), existing); err != nil {
		t.Fatalf("Save(existing): %v", err)
	}
	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: shared, Store: store, OwnershipEnforced: true,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	_, err = svc.CreateSessionWithProfile(session.WithPrincipal(context.Background(), &alice), session.ModeDefault,
		session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID(id))
	if !errors.Is(err, server.ErrInvalidArgument) || !strings.Contains(err.Error(), "different request") {
		t.Fatalf("main create over scheduled session = %v, want different-request refusal", err)
	}
}

// TestCreateSessionWithSessionIDCollisionRejected: an override id that collides
// with a LIVE per-session engine (one already in the sessionEngines map) is
// rejected with ErrInvalidArgument — it would shadow an in-flight session.
func TestCreateSessionWithSessionIDCollisionRejected(t *testing.T) {
	var closed atomic.Int32
	perSession := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.TextTurn("per-session reply")),
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	factory := func(_ context.Context, _ server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, _ session.PermissionMode) (server.SessionEngineResult, error) {
		return server.SessionEngineResult{Engine: perSession, Close: func() error { closed.Add(1); return nil }}, nil
	}
	svc := newMCPService(t, "SHARED-REPLY", factory)

	// Create a session under a known id via a non-zero selector (registers a
	// per-session engine in the sessionEngines map).
	const live = "sched--live-1234"
	first, err := svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-x"},
		server.ProfileDefault,
		server.WithSessionID(session.SessionID(live)),
	)
	if err != nil {
		t.Fatalf("first CreateSessionWithProfile: %v", err)
	}
	if string(first.ID) != live {
		t.Fatalf("first session id = %q, want %q", first.ID, live)
	}
	defer svc.CloseSession(first.ID)

	// A second create with the SAME override id must be rejected (the live engine
	// collides). This is the shared-engine fast path (zero selector), which still
	// consults the sessionEngines map for the collision check.
	_, err = svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{},
		server.ProfileDefault,
		server.WithSessionID(session.SessionID(live)),
	)
	if err == nil {
		t.Fatal("second CreateSessionWithProfile with a colliding id succeeded, want ErrInvalidArgument")
	}
	if !errors.Is(err, server.ErrInvalidArgument) {
		t.Errorf("collision err = %v, want ErrInvalidArgument", err)
	}
	if !strings.Contains(err.Error(), live) {
		t.Errorf("collision err = %v, want it to name the colliding id %q", err, live)
	}
}

// TestCreateSessionWithSessionIDSharedEngineCollisionRejected: a SHARED-engine
// session (empty selector, default profile, default workspace) does NOT register
// in sessionEngines — it is only persisted in the store. A second create under
// the same id must still be rejected via the store-probe collision source, not
// silently succeed and clobber the persisted session. This closes the
// fast-path-no-op gap: the pre-fix check only read sessionEngines.
func TestCreateSessionWithSessionIDSharedEngineCollisionRejected(t *testing.T) {
	svc := newService(t, mockllm.New(mockllm.TextTurn("ok")), nil)

	const id = "sched--shared-5678"
	first, err := svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault,
		server.WithSessionID(session.SessionID(id)),
	)
	if err != nil {
		t.Fatalf("first CreateSessionWithProfile: %v", err)
	}
	if string(first.ID) != id {
		t.Fatalf("first session id = %q, want %q", first.ID, id)
	}

	// A second create with the SAME id must be rejected — the first create took
	// the shared-engine fast path (never entered sessionEngines) but IS persisted,
	// so the store probe detects the collision.
	_, err = svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault,
		server.WithSessionID(session.SessionID(id)),
	)
	if err == nil {
		t.Fatal("second CreateSessionWithProfile with a colliding persisted id succeeded, want ErrInvalidArgument")
	}
	if !errors.Is(err, server.ErrInvalidArgument) {
		t.Errorf("collision err = %v, want ErrInvalidArgument", err)
	}
	if !strings.Contains(err.Error(), id) {
		t.Errorf("collision err = %v, want it to name the colliding id %q", err, id)
	}
}

// TestCreateSessionWithSessionIDConcurrentTOCTOU is the headline TOCTOU guard:
// two concurrent creates with the SAME WithSessionID id must resolve to EXACTLY
// ONE success and one ErrInvalidArgument rejection — never two successes (the
// old race passed a check that read only sessionEngines and released s.mu before
// the factory call + registration). The reservedIDs in-flight map (or the store
// probe, if the winner already persisted) rejects the loser deterministically.
// Run under -race.
func TestCreateSessionWithSessionIDConcurrentTOCTOU(t *testing.T) {
	svc := newService(t, mockllm.New(mockllm.TextTurn("ok")), nil)
	const id = "sched--race-9999"

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			defer wg.Done()
			_, err := svc.CreateSessionWithProfile(
				context.Background(), session.ModeDefault, session.Limits{},
				server.ProviderSelector{}, server.ProfileDefault,
				server.WithSessionID(session.SessionID(id)),
			)
			errs[i] = err
		}(i)
	}
	wg.Wait()

	nSuccess, nReject := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			nSuccess++
		case errors.Is(err, server.ErrInvalidArgument):
			nReject++
		default:
			t.Fatalf("unexpected error from concurrent create: %v", err)
		}
	}
	if nSuccess != 1 || nReject != 1 {
		t.Fatalf("concurrent creates = %d success, %d reject; want exactly 1 and 1 (errs=%v)", nSuccess, nReject, errs)
	}
}

func TestCreateSessionWithSessionIDCrossServiceRetryIsIdempotent(t *testing.T) {
	store := &barrierCreateStore{Store: memstore.New(), release: make(chan struct{})}
	shared := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(nil, nil), Model: "test-model",
	})
	newSvc := func() *server.Service {
		svc, err := newPlacementTestService(server.Config{
			Engine: shared, Store: store, OwnershipEnforced: true,
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		return svc
	}
	services := []*server.Service{newSvc(), newSvc()}
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	ctx := session.WithPrincipal(context.Background(), &alice)
	const id session.SessionID = "cross-service-idempotent"

	var wg sync.WaitGroup
	results := make([]*session.Session, 2)
	errs := make([]error, 2)
	wg.Add(2)
	for i := range services {
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = services[i].CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{},
				server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID(id))
		}(i)
	}
	wg.Wait()
	for i := range errs {
		if errs[i] != nil || results[i] == nil || results[i].ID != id {
			t.Fatalf("creator %d = (%+v, %v), want idempotent success", i, results[i], errs[i])
		}
	}
	stored, err := store.Load(context.Background(), id)
	if err != nil || stored.Owner == nil || !stored.Owner.SameIdentity(&alice) {
		t.Fatalf("stored winner = (%+v, %v), want Alice-owned session", stored, err)
	}
}

type barrierCreateStore struct {
	*memstore.Store
	entered atomic.Int32
	release chan struct{}
}

func (s *barrierCreateStore) Create(ctx context.Context, sess *session.Session) error {
	if s.entered.Add(1) == 2 {
		close(s.release)
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.Store.Create(ctx, sess)
}

// TestCreateSessionWithSessionIDEmptyRejected pins that WithSessionID("") is
// REJECTED (the option's doc promises it) rather than silently minting a random
// id. idSet distinguishes "called with empty" from "never called".
func TestCreateSessionWithSessionIDEmptyRejected(t *testing.T) {
	svc := newService(t, mockllm.New(mockllm.TextTurn("ok")), nil)
	_, err := svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault,
		server.WithSessionID(""),
	)
	if err == nil {
		t.Fatal("WithSessionID(\"\") succeeded, want ErrInvalidArgument")
	}
	if !errors.Is(err, server.ErrInvalidArgument) {
		t.Errorf("err = %v, want ErrInvalidArgument", err)
	}
}

// loadErrStore wraps a memstore so Load returns a synthetic INFRA fault (a
// non-ErrSessionNotFound error), exercising the reserveSessionID probe branch
// that must PROPAGATE the fault rather than silently treat the id as clear.
type loadErrStore struct {
	*memstore.Store
	loadErr error
}

func (s *loadErrStore) Load(context.Context, session.SessionID) (*session.Session, error) {
	return nil, s.loadErr
}

// TestCreateSessionWithSessionIDLoadProbeInfraFault: when the store's Load
// returns an infra fault during the collision probe, creation fails closed with a
// content-free internal category rather than exposing backend details.
func TestCreateSessionWithSessionIDLoadProbeInfraFault(t *testing.T) {
	infra := errors.New("boom: store backend unreachable")
	store := &loadErrStore{Store: memstore.New(), loadErr: infra}
	svc := newServiceWithStore(t, store)

	_, err := svc.CreateSessionWithProfile(
		context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault,
		server.WithSessionID("sched--probe-1"),
	)
	if !errors.Is(err, server.ErrInternal) || strings.Contains(err.Error(), infra.Error()) {
		t.Fatalf("err = %v, want content-free ErrInternal", err)
	}
}
