// Command consumer is the reference host of the session module: a program
// outside this repository's module path that builds and runs a Harness API
// server from github.com/stacklok/mecatl/session alone, with the engine and
// contracts modules from the checkout (CI) or at the versions session/go.mod
// pins (publication).
//
// .github/scripts/session-consumer.sh copies it into a throwaway module
// (example.test/sessionhost, GOWORK=off) and runs it. It serves gRPC and HTTP
// on loopback, drives a session through every step below in order, exits
// non-zero at the first failed assertion, and prints PASS as its last line.
//
// It lives under testdata so its imports never enter session/go.mod. It
// imports only the session module, the engine module, the contracts module,
// gRPC, protobuf and the standard library; never the root module.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/contracts/sessionaffinity"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/session/server"
)

const (
	workspaceRoot  = "/ws"
	placementScope = server.PlacementScope("consumer")
	defaultModel   = "host-default-model"
	providerID     = "host-provider"
	switchedModel  = "model-the-host-never-listed"
	firstReply     = "hello from the host's mock"
	steerText      = "also look at the second file"
	steeredReply   = "done after the steer"
	stepTimeout    = 10 * time.Second
	runDeadline    = 60 * time.Second
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), runDeadline)
	defer cancel()
	go func() {
		<-ctx.Done()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fmt.Fprintf(os.Stderr, "FAIL: the run exceeded its %s deadline\n", runDeadline)
			os.Exit(1)
		}
	}()
	if err := run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("PASS")
}

// holdTool blocks its run until released or cancelled, so a test can steer or
// cancel a run that is genuinely live.
type holdTool struct {
	mu      sync.Mutex
	started chan struct{}
	release chan struct{}
}

func (h *holdTool) arm() (started, release chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.started, h.release = make(chan struct{}), make(chan struct{})
	return h.started, h.release
}

func (*holdTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: "Hold", Description: "Hold: waits until released", Schema: json.RawMessage(`{"type":"object"}`)}
}

func (*holdTool) ReadOnly() bool { return true }

func (h *holdTool) Execute(ctx context.Context, in session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	// Take started under the lock and clear it, so a second Hold call in one armed
	// run (a retry, or a script that calls Hold twice) never closes it again.
	h.mu.Lock()
	started, release := h.started, h.release
	h.started = nil
	h.mu.Unlock()
	if release == nil {
		return session.NewToolError(in.ID, "Hold was called before the test armed it"), nil
	}
	if started != nil {
		close(started)
	}
	select {
	case <-release:
		return session.NewToolResult(in.ID, "held ok"), nil
	case <-ctx.Done():
		return session.ToolResult{}, ctx.Err()
	}
}

var _ tool.Tool = (*holdTool)(nil)

// hostPlacement is the host's PlacementProvider: every session binds to one
// in-memory workspace. It implements PlacementReattacher too, which every
// prompt uses to resolve the session's placement.
type hostPlacement struct{}

var (
	_ server.PlacementProvider   = hostPlacement{}
	_ server.PlacementReattacher = hostPlacement{}
)

func (hostPlacement) Bind(_ context.Context, req server.PlacementBindRequest) (server.PlacementBinding, error) {
	if req.Selector.Kind == server.PlacementSelectorNoFS {
		return server.PlacementBinding{}, server.ErrInvalidPlacementSelection
	}
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: workspaceRoot, Revision: "consumer-v1"}
	return binding(ref)
}

// Reattach is a test stub: it trusts req.Ref as given. A real provider
// authorizes the principal and scope and resolves only refs it issued.
func (hostPlacement) Reattach(_ context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	return binding(req.Ref)
}

func binding(ref session.EnvironmentRef) (server.PlacementBinding, error) {
	env, err := tool.NewEnvironment(ref, memfs.NewWorkspace(ref.ID), memledger.New(), nil)
	if err != nil {
		return server.PlacementBinding{}, err
	}
	return server.PlacementBinding{Ref: ref, Environment: env}, nil
}

// bindOnlyPlacement implements only the declared PlacementProvider method.
type bindOnlyPlacement struct{}

func (bindOnlyPlacement) Bind(ctx context.Context, req server.PlacementBindRequest) (server.PlacementBinding, error) {
	return hostPlacement{}.Bind(ctx, req)
}

// saveOnlyStore hides the atomic Create of the store it wraps.
type saveOnlyStore struct{ port.SessionStore }

// hostValidator is the host's edge verifier: the bearer names the subject. It is
// a test stub that verifies nothing; a real host validates a signed token here
// (for example OIDC) and never copies this.
type hostValidator struct{}

var _ server.PrincipalValidator = hostValidator{}

func (hostValidator) Validate(_ context.Context, bearer string) (*session.Principal, error) {
	if bearer != "alice" && bearer != "bob" {
		return nil, server.ErrInvalidToken
	}
	return &session.Principal{Issuer: "https://idp.example.test", Subject: bearer, GrantType: session.GrantTypeUser}, nil
}

// requests records every model request the shared engine's mock receives.
type requests struct {
	mu   sync.Mutex
	seen []port.LLMRequest
}

func (r *requests) observe(req port.LLMRequest) {
	r.mu.Lock()
	r.seen = append(r.seen, req)
	r.mu.Unlock()
}

func (r *requests) since(n int) []port.LLMRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]port.LLMRequest(nil), r.seen[n:]...)
}

func (r *requests) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

// factoryLog records the per-session engines the SessionEngine factory built.
type factoryLog struct {
	mu     sync.Mutex
	models []string
}

func (f *factoryLog) built() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.models...)
}

type host struct {
	svc     *server.Service
	store   *memstore.Store
	hold    *holdTool
	reqs    *requests
	factory *factoryLog
	client  mecatlv1.HarnessServiceClient
	httpURL string
}

func run(ctx context.Context) error {
	h := &host{store: memstore.New(), hold: &holdTool{}, reqs: &requests{}, factory: &factoryLog{}}

	// 1. The shared engine, from the engine module alone.
	catalog := tool.NewCatalog()
	catalog.MustRegister(h.hold)
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(h.reqs.observe)},
		mockllm.TextTurn(firstReply), // c
		mockllm.ToolCallTurn(session.NewToolCall("hold-1", "Hold", json.RawMessage(`{}`))), // d
		mockllm.TextTurn(steeredReply), // d, after the steer
		mockllm.ToolCallTurn(session.NewToolCall("hold-2", "Hold", json.RawMessage(`{}`))), // e
	)
	shared := agent.NewEngine(agent.Deps{
		LLM: llm, Catalog: catalog, Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model: defaultModel, Store: h.store, Interactive: true, EnableSteer: true,
	})

	// 3. The per-session engine factory.
	var sessionEngine server.SessionEngineFactory = func(_ context.Context, sel server.ProviderSelector, specs []server.MCPServerSpec, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
		if len(specs) != 0 {
			return server.SessionEngineResult{}, fmt.Errorf("%w: this host mounts no client MCP servers", server.ErrInvalidArgument)
		}
		if sel.ProviderID != "" && sel.ProviderID != providerID {
			return server.SessionEngineResult{}, fmt.Errorf("%w: unknown provider %q", server.ErrInvalidArgument, sel.ProviderID)
		}
		model := sel.ModelID
		if model == "" {
			model = defaultModel
		}
		h.factory.mu.Lock()
		h.factory.models = append(h.factory.models, model)
		h.factory.mu.Unlock()
		engine := agent.NewEngine(agent.Deps{
			LLM: mockllm.New(mockllm.TextTurn("reply from " + model)), Catalog: tool.NewCatalog(),
			Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
			Model:  model, Store: h.store, Interactive: true, EnableSteer: true,
		})
		return server.SessionEngineResult{
			Engine: engine, ProviderID: providerID, ModelID: model,
			Capabilities: port.ProviderCapabilities{}, BuiltForMode: mode,
			Close: func() error { return nil },
		}, nil
	}

	// 4. The service. Models stays nil, so SetModel passes any model id.
	cfg := server.Config{
		Engine:               shared,
		Store:                h.store,
		PlacementProvider:    hostPlacement{},
		PlacementScope:       placementScope,
		SharedEngineRoot:     workspaceRoot,
		DefaultLimits:        session.Limits{MaxTurns: 8},
		DefaultCapabilities:  port.ProviderCapabilities{},
		DefaultResolvedModel: server.ResolvedModel{ProviderID: providerID, ModelID: defaultModel},
		SessionEngine:        sessionEngine,
	}
	svc, err := server.NewService(cfg)
	if err != nil {
		return fmt.Errorf("NewService: %w", err)
	}
	h.svc = svc

	// 5. Both transports on loopback.
	gs := grpc.NewServer()
	mecatlv1.RegisterHarnessServiceServer(gs, server.NewHarnessServer(svc))
	grpcLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go func() { _ = gs.Serve(grpcLis) }()
	httpLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	hs := &http.Server{Handler: server.NewHTTPHandler(svc), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = hs.Serve(httpLis) }()
	h.httpURL = "http://" + httpLis.Addr().String()
	conn, err := grpc.NewClient(grpcLis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	h.client = mecatlv1.NewHarnessServiceClient(conn)

	// 6. Call and assert, in order.
	if err := h.compatibility(ctx); err != nil {
		return fmt.Errorf("step a (compatibility): %w", err)
	}
	id, err := h.create(ctx)
	if err != nil {
		return fmt.Errorf("step b (create): %w", err)
	}
	if err := h.prompt(ctx, id); err != nil {
		return fmt.Errorf("step c (prompt): %w", err)
	}
	if err := h.steer(ctx, id); err != nil {
		return fmt.Errorf("step d (steer): %w", err)
	}
	if err := h.cancel(ctx, id); err != nil {
		return fmt.Errorf("step e (cancel): %w", err)
	}
	if err := h.setModel(ctx, id); err != nil {
		return fmt.Errorf("step f (SetModel): %w", err)
	}
	if err := h.listAndDelete(ctx, id); err != nil {
		return fmt.Errorf("step g (list and delete): %w", err)
	}
	if err := h.affinity(ctx, id); err != nil {
		return fmt.Errorf("step h (affinity header): %w", err)
	}
	if err := ownership(ctx, cfg); err != nil {
		return fmt.Errorf("step i (ownership configuration): %w", err)
	}

	// 7. Shut down.
	drainCtx, cancelDrain := context.WithTimeout(ctx, stepTimeout)
	defer cancelDrain()
	if err := svc.GracefulDrain(drainCtx); err != nil {
		return fmt.Errorf("GracefulDrain: %w", err)
	}
	svc.Close()
	gs.GracefulStop()
	if err := hs.Shutdown(drainCtx); err != nil {
		return fmt.Errorf("HTTP shutdown: %w", err)
	}
	fmt.Println("shutdown: ok")
	return nil
}

// a: compatibility info over gRPC and HTTP; the optional features left nil
// report off.
func (h *host) compatibility(ctx context.Context) error {
	grpcInfo, err := h.client.GetCompatibilityInfo(ctx, &mecatlv1.GetCompatibilityInfoRequest{})
	if err != nil {
		return fmt.Errorf("gRPC GetCompatibilityInfo: %w", err)
	}
	body, code, err := h.httpGet(ctx, "/v1/compatibility", nil)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("HTTP GET /v1/compatibility: status %d: %s", code, body)
	}
	var httpInfo mecatlv1.GetCompatibilityInfoResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &httpInfo); err != nil {
		return fmt.Errorf("decode HTTP compatibility: %w", err)
	}
	for transport, info := range map[string]*mecatlv1.GetCompatibilityInfoResponse{"gRPC": grpcInfo, "HTTP": &httpInfo} {
		if info.GetApiMajor() != server.APIMajor {
			return fmt.Errorf("%s api_major = %d, want %d", transport, info.GetApiMajor(), server.APIMajor)
		}
		caps := info.GetCapabilities()
		if caps == nil {
			return fmt.Errorf("%s compatibility has no capabilities", transport)
		}
		if caps.GetMcp() || caps.GetMemory() || caps.GetSkills() || caps.GetTeams() {
			return fmt.Errorf("%s reports an optional feature on: mcp=%v memory=%v skills=%v teams=%v", transport, caps.GetMcp(), caps.GetMemory(), caps.GetSkills(), caps.GetTeams())
		}
		if !slices.Contains(info.GetFeatures(), server.FeatureSessionModelSwitch) {
			return fmt.Errorf("%s features %v lack %s although SessionEngine is set", transport, info.GetFeatures(), server.FeatureSessionModelSwitch)
		}
	}
	fmt.Printf("step a: ok (api_major %d over gRPC and HTTP, mcp/memory/skills/teams off)\n", server.APIMajor)
	return nil
}

// b: create.
func (h *host) create(ctx context.Context) (string, error) {
	resp, err := h.client.CreateSession(ctx, &mecatlv1.CreateSessionRequest{})
	if err != nil {
		return "", err
	}
	if resp.GetSessionId() == "" {
		return "", errors.New("empty session id")
	}
	if resp.GetSessionCapabilities() == nil {
		return "", errors.New("no session_capabilities")
	}
	if rm := resp.GetResolvedModel(); rm.GetProviderId() != providerID || rm.GetModelId() != defaultModel {
		return "", fmt.Errorf("resolved_model = %s/%s, want %s/%s", rm.GetProviderId(), rm.GetModelId(), providerID, defaultModel)
	}
	fmt.Printf("step b: ok (session %s on %s/%s)\n", resp.GetSessionId(), providerID, defaultModel)
	return resp.GetSessionId(), nil
}

// c: a prompt through Converse ends in the mock's reply, and the session is
// left at rest with the user and assistant messages.
func (h *host) prompt(ctx context.Context, id string) error {
	c, err := h.open(ctx, id, "say hello")
	if err != nil {
		return err
	}
	res, err := c.untilResult(nil)
	if err != nil {
		return err
	}
	if err := c.finish(); err != nil {
		return err
	}
	if res.GetStop() != string(session.StopEndTurn) || res.GetText() != firstReply {
		return fmt.Errorf("result = stop %q text %q, want %q %q", res.GetStop(), res.GetText(), session.StopEndTurn, firstReply)
	}
	got, err := h.client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: id})
	if err != nil {
		return fmt.Errorf("GetSession: %w", err)
	}
	if state := got.GetSession().GetState(); state != string(session.StateCompleted) {
		return fmt.Errorf("session state = %q, want %q", state, session.StateCompleted)
	}
	transcript, err := h.client.GetSessionTranscript(ctx, &mecatlv1.GetSessionTranscriptRequest{SessionId: id})
	if err != nil {
		return fmt.Errorf("GetSessionTranscript: %w", err)
	}
	msgs := transcript.GetMessages()
	if len(msgs) != 2 || msgs[0].GetRole() != string(session.RoleUser) || msgs[0].GetText() != "say hello" ||
		msgs[1].GetRole() != string(session.RoleAssistant) || msgs[1].GetText() != firstReply {
		return fmt.Errorf("transcript = %v, want the user prompt and the assistant reply", msgs)
	}
	fmt.Printf("step c: ok (reply %q, state %s, 2 messages)\n", res.GetText(), session.StateCompleted)
	return nil
}

// d: a steer sent while the blocking tool holds the run reaches the next
// model request.
func (h *host) steer(ctx context.Context, id string) error {
	started, release := h.hold.arm()
	before := h.reqs.count()
	c, err := h.open(ctx, id, "use the tool")
	if err != nil {
		return err
	}
	if err := waitFor(ctx, started, "the tool to hold the run"); err != nil {
		return err
	}
	if err := c.stream.Send(&mecatlv1.ConverseRequest{Kind: &mecatlv1.ConverseRequest_Steer{Steer: &mecatlv1.Steer{Text: steerText}}}); err != nil {
		return fmt.Errorf("send steer: %w", err)
	}
	var outcome mecatlv1.SteerOutcome
	res, err := c.untilResult(func(ev *mecatlv1.Event) {
		if ev.GetType() == "steer.outcome" && outcome == mecatlv1.SteerOutcome_STEER_OUTCOME_UNSPECIFIED {
			outcome = ev.GetSteerOutcome().GetOutcome()
			close(release)
		}
	})
	if err != nil {
		return err
	}
	if err := c.finish(); err != nil {
		return err
	}
	if outcome != mecatlv1.SteerOutcome_STEER_OUTCOME_ACCEPTED {
		return fmt.Errorf("steer.outcome = %v, want ACCEPTED", outcome)
	}
	if res.GetText() != steeredReply {
		return fmt.Errorf("result text = %q, want %q", res.GetText(), steeredReply)
	}
	// The request after the tool result carries the steer as the newest user
	// message.
	reached := false
	for _, req := range h.reqs.since(before) {
		if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == session.RoleUser && req.Messages[n-1].Text == steerText {
			reached = true
		}
	}
	if !reached {
		return fmt.Errorf("the steer text %q did not reach a model request after the steer", steerText)
	}
	fmt.Println("step d: ok (steer accepted and in the next model request)")
	return nil
}

// e: a cancel sent while the blocking tool holds the run ends it, and no live
// run is left.
func (h *host) cancel(ctx context.Context, id string) error {
	started, _ := h.hold.arm()
	c, err := h.open(ctx, id, "hold again")
	if err != nil {
		return err
	}
	if err := waitFor(ctx, started, "the tool to hold the run"); err != nil {
		return err
	}
	if err := c.stream.Send(&mecatlv1.ConverseRequest{Kind: &mecatlv1.ConverseRequest_Cancel{Cancel: &mecatlv1.Cancel{}}}); err != nil {
		return fmt.Errorf("send cancel: %w", err)
	}
	res, err := c.untilResult(nil)
	if err != nil {
		if h.svc.IsLive(session.SessionID(id)) {
			return fmt.Errorf("the run is still live after cancel: %w", err)
		}
		return err
	}
	if err := c.finish(); err != nil {
		return err
	}
	if res.GetStop() != string(session.StopCancelled) {
		return fmt.Errorf("result stop = %q, want %q", res.GetStop(), session.StopCancelled)
	}
	if h.svc.IsLive(session.SessionID(id)) {
		return errors.New("the run is still live after the cancelled result")
	}
	got, err := h.client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: id})
	if err != nil {
		return fmt.Errorf("GetSession: %w", err)
	}
	if state := got.GetSession().GetState(); state != string(session.StateCancelled) {
		return fmt.Errorf("session state = %q, want %q", state, session.StateCancelled)
	}
	fmt.Println("step e: ok (stop cancelled, no live run)")
	return nil
}

// f: SetModel to a model the host never listed builds one per-session engine;
// an empty model id is refused.
func (h *host) setModel(ctx context.Context, id string) error {
	model := switchedModel
	resp, err := h.client.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: id, ModelId: &model})
	if err != nil {
		return fmt.Errorf("SetModel(%s): %w", model, err)
	}
	if got := resp.GetSession().GetResolvedModel().GetModelId(); got != model {
		return fmt.Errorf("SetModel response model = %q, want %q", got, model)
	}
	got, err := h.client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: id})
	if err != nil {
		return fmt.Errorf("GetSession: %w", err)
	}
	if rm := got.GetSession().GetResolvedModel(); rm.GetModelId() != model || rm.GetProviderId() != providerID {
		return fmt.Errorf("GetSession resolved_model = %s/%s, want %s/%s", rm.GetProviderId(), rm.GetModelId(), providerID, model)
	}
	if built := h.factory.built(); len(built) != 1 || built[0] != model {
		return fmt.Errorf("SessionEngine built %v, want exactly [%s]", built, model)
	}
	// The next prompt runs on the per-session engine.
	c, err := h.open(ctx, id, "which model?")
	if err != nil {
		return err
	}
	res, err := c.untilResult(nil)
	if err != nil {
		return err
	}
	if err := c.finish(); err != nil {
		return err
	}
	if want := "reply from " + model; res.GetText() != want {
		return fmt.Errorf("reply after SetModel = %q, want %q", res.GetText(), want)
	}
	if _, err := h.client.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: id}); status.Code(err) != codes.InvalidArgument {
		return fmt.Errorf("SetModel without model_id = %v, want InvalidArgument", err)
	}
	fmt.Printf("step f: ok (switched to %s, one factory build, SetModel without model_id refused)\n", model)
	return nil
}

// g: list, delete, then the session is gone.
func (h *host) listAndDelete(ctx context.Context, id string) error {
	listed, err := h.listed(ctx, id)
	if err != nil {
		return err
	}
	if !listed {
		return fmt.Errorf("ListSessions omits %s", id)
	}
	if _, err := h.client.DeleteSession(ctx, &mecatlv1.DeleteSessionRequest{SessionId: id}); err != nil {
		return fmt.Errorf("DeleteSession: %w", err)
	}
	if _, err := h.client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: id}); status.Code(err) != codes.NotFound {
		return fmt.Errorf("GetSession after delete = %v, want NotFound", err)
	}
	if listed, err = h.listed(ctx, id); err != nil {
		return err
	}
	if listed {
		return fmt.Errorf("ListSessions still lists %s after delete", id)
	}
	fmt.Println("step g: ok (listed, deleted, then NotFound and unlisted)")
	return nil
}

func (h *host) listed(ctx context.Context, id string) (bool, error) {
	resp, err := h.client.ListSessions(ctx, &mecatlv1.ListSessionsRequest{})
	if err != nil {
		return false, fmt.Errorf("ListSessions: %w", err)
	}
	for _, s := range resp.GetSessions() {
		if s.GetSessionId() == id {
			return true, nil
		}
	}
	return false, nil
}

// h: a session route with a session-affinity header naming another session is
// answered with 400, before the route looks the session up (without the
// header the deleted session is 404).
func (h *host) affinity(ctx context.Context, id string) error {
	body, code, err := h.httpGet(ctx, "/v1/sessions/"+id, map[string]string{sessionaffinity.HeaderName: "another-session"})
	if err != nil {
		return err
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("wrong %s header: status %d (%s), want 400", sessionaffinity.HeaderName, code, body)
	}
	if _, code, err = h.httpGet(ctx, "/v1/sessions/"+id, nil); err != nil {
		return err
	}
	if code != http.StatusNotFound {
		return fmt.Errorf("no affinity header on the deleted session: status %d, want 404", code)
	}
	fmt.Println("step h: ok (wrong affinity header answered 400)")
	return nil
}

// i: NewService refuses OwnershipEnforced with a store that cannot create
// atomically, and a PlacementProvider without Reattach; a host that sets
// OwnershipEnforced puts a verified principal on every request through its
// edge, and a CreateSession request without one is refused.
func ownership(ctx context.Context, base server.Config) error {
	cfg := base
	cfg.SessionEngine = nil
	cfg.OwnershipEnforced = true
	cfg.Store = saveOnlyStore{SessionStore: memstore.New()}
	if svc, err := server.NewService(cfg); !errors.Is(err, server.ErrConfig) || !strings.Contains(err.Error(), "atomic create") || svc != nil {
		return fmt.Errorf("NewService(ownership, store without atomic create) = %v, want an error wrapping ErrConfig naming atomic create", err)
	}
	bindOnly := base
	bindOnly.PlacementProvider = bindOnlyPlacement{}
	if svc, err := server.NewService(bindOnly); !errors.Is(err, server.ErrConfig) || !strings.Contains(err.Error(), "Reattach") || svc != nil {
		return fmt.Errorf("NewService(PlacementProvider without Reattach) = %v, want an error wrapping ErrConfig naming Reattach", err)
	}

	store := memstore.New()
	engine := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model: defaultModel, Store: store,
	})
	cfg.Engine, cfg.Store = engine, store
	owned, err := server.NewService(cfg)
	if err != nil {
		return fmt.Errorf("NewService(ownership, memstore) = %v, want nil", err)
	}
	defer owned.Close()
	// A CreateSession request that reaches the handler without a principal is
	// refused: the session would be ownerless and unreachable.
	if _, err := server.NewHarnessServer(owned).CreateSession(ctx, &mecatlv1.CreateSessionRequest{}); status.Code(err) != codes.FailedPrecondition {
		return fmt.Errorf("CreateSession request without a principal under ownership = %v, want FailedPrecondition", err)
	}

	// The host's edge: a PrincipalValidator behind the module's authenticator.
	auth := server.NewAuthenticator(server.SecurityConfig{Validator: hostValidator{}})
	defer auth.Close()
	gs := grpc.NewServer(grpc.UnaryInterceptor(auth.UnaryInterceptor()), grpc.StreamInterceptor(auth.StreamInterceptor()))
	mecatlv1.RegisterHarnessServiceServer(gs, server.NewHarnessServer(owned))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go func() { _ = gs.Serve(lis) }()
	defer gs.GracefulStop()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	client := mecatlv1.NewHarnessServiceClient(conn)
	as := func(bearer string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+bearer)
	}
	if _, err := client.CreateSession(ctx, &mecatlv1.CreateSessionRequest{}); status.Code(err) != codes.Unauthenticated {
		return fmt.Errorf("create without a bearer = %v, want Unauthenticated", err)
	}
	created, err := client.CreateSession(as("alice"), &mecatlv1.CreateSessionRequest{})
	if err != nil {
		return fmt.Errorf("create as alice: %w", err)
	}
	if _, err := client.GetSession(as("alice"), &mecatlv1.GetSessionRequest{SessionId: created.GetSessionId()}); err != nil {
		return fmt.Errorf("alice reads her session: %w", err)
	}
	if _, err := client.GetSession(as("bob"), &mecatlv1.GetSessionRequest{SessionId: created.GetSessionId()}); status.Code(err) != codes.NotFound {
		return fmt.Errorf("bob reads alice's session = %v, want NotFound", err)
	}
	fmt.Println("step i: ok (NewService refuses a store without atomic create and a provider without Reattach; ownership needs the edge's principal)")
	return nil
}

func waitFor(ctx context.Context, ch <-chan struct{}, what string) error {
	select {
	case <-ch:
		return nil
	case <-time.After(stepTimeout):
		return fmt.Errorf("timed out waiting for %s", what)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *host) httpGet(ctx context.Context, path string, headers map[string]string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.httpURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("HTTP GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return body, resp.StatusCode, err
}

// conversation is one Converse stream whose events a goroutine forwards.
type conversation struct {
	stream mecatlv1.HarnessService_ConverseClient
	events chan *mecatlv1.Event
	done   chan error
}

func (h *host) open(ctx context.Context, id, text string) (*conversation, error) {
	stream, err := h.client.Converse(ctx)
	if err != nil {
		return nil, fmt.Errorf("Converse: %w", err)
	}
	if err := stream.Send(&mecatlv1.ConverseRequest{Kind: &mecatlv1.ConverseRequest_Prompt{Prompt: &mecatlv1.Prompt{SessionId: id, Text: text}}}); err != nil {
		return nil, fmt.Errorf("send prompt: %w", err)
	}
	c := &conversation{stream: stream, events: make(chan *mecatlv1.Event, 64), done: make(chan error, 1)}
	go func() {
		defer close(c.events)
		for {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				c.done <- nil
				return
			}
			if err != nil {
				c.done <- err
				return
			}
			c.events <- resp.GetEvent()
		}
	}()
	return c, nil
}

// untilResult reads events until the terminal result, passing each to on.
func (c *conversation) untilResult(on func(*mecatlv1.Event)) (*mecatlv1.Result, error) {
	timeout := time.After(stepTimeout)
	var seen []string
	for {
		select {
		case ev, ok := <-c.events:
			if !ok {
				return nil, fmt.Errorf("stream ended without a result after %v: %v", seen, <-c.done)
			}
			seen = append(seen, ev.GetType())
			if on != nil {
				on(ev)
			}
			if ev.GetType() == string(session.EvResult) {
				return ev.GetResult(), nil
			}
		case <-timeout:
			return nil, fmt.Errorf("no result within %s (events %v)", stepTimeout, seen)
		}
	}
}

// finish half-closes the stream and waits for the server to end it, so the
// run has been deregistered when it returns.
func (c *conversation) finish() error {
	if err := c.stream.CloseSend(); err != nil {
		return err
	}
	timeout := time.After(stepTimeout)
	for {
		select {
		case _, ok := <-c.events:
			if !ok {
				return <-c.done
			}
		case <-timeout:
			return fmt.Errorf("the stream did not end within %s", stepTimeout)
		}
	}
}
