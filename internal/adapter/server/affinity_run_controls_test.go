package server_test

// The run-control affinity contract across replicas (issue #3193, design note
// 21). Two Services, A and B, share one store, one event log and one lease
// backend, as replicas behind a gateway do. A run on A is held open by a
// blocking tool. These tests pin what each request answers on the replica that
// runs the run and on the one that does not, over HTTP and gRPC, and what
// changes once the run has settled, with Config.LeaseReleaseWhenIdle off and on.
//
// The contract they pin is written once, in "Run controls across replicas" in
// docs/architecture/deployment-and-hardening.md. Change both together.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/contracts/sessionaffinity"
	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// affinityWait bounds every wait in this file: a step that does not happen in
// time fails fast and names itself.
const affinityWait = 5 * time.Second

// affinityGate is a read-only tool that holds its run mid-dispatch until it is
// opened or the run is cancelled. Each call signals entered. rearm makes the
// next call hold again.
type affinityGate struct {
	entered chan struct{}
	mu      sync.Mutex
	release chan struct{}
	opened  bool
}

func newAffinityGate() *affinityGate {
	return &affinityGate{entered: make(chan struct{}, 4), release: make(chan struct{})}
}

func (*affinityGate) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: "Hold", Description: "Hold: test tool", Schema: json.RawMessage(`{"type":"object"}`)}
}

func (*affinityGate) ReadOnly() bool { return true }

func (g *affinityGate) Execute(ctx context.Context, in session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	g.mu.Lock()
	release := g.release
	g.mu.Unlock()
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-release:
		return session.NewToolResult(in.ID, "held"), nil
	case <-ctx.Done():
		return session.ToolResult{}, ctx.Err()
	}
}

func (g *affinityGate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.opened {
		g.opened = true
		close(g.release)
	}
}

func (g *affinityGate) rearm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.opened {
		g.opened = false
		g.release = make(chan struct{})
	}
}

var _ tool.Tool = (*affinityGate)(nil)

// affinityChangeTool is a mutating tool, so a policy without rules asks before
// it runs.
type affinityChangeTool struct{}

func (affinityChangeTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: "Change", Description: "Change: test tool", Schema: json.RawMessage(`{"type":"object"}`)}
}

func (affinityChangeTool) ReadOnly() bool { return false }

func (affinityChangeTool) Execute(_ context.Context, in session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	return session.NewToolResult(in.ID, "changed"), nil
}

var _ tool.Tool = affinityChangeTool{}

// affinityRequests records the model requests one replica's provider receives.
type affinityRequests struct {
	mu   sync.Mutex
	reqs []port.LLMRequest
}

func (r *affinityRequests) observe(req port.LLMRequest) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.mu.Unlock()
}

// userTexts returns the user-message texts of every recorded request.
func (r *affinityRequests) userTexts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, req := range r.reqs {
		for _, m := range req.Messages {
			if m.Role == session.RoleUser {
				out = append(out, m.Text)
			}
		}
	}
	return out
}

type affinityReplica struct {
	name string
	svc  *server.Service
	http *httptest.Server
	grpc mecatlv1.HarnessServiceClient
	gate *affinityGate
	reqs *affinityRequests
}

type affinityCluster struct {
	store *memstore.Store
	log   *memstore.EventLog
	lease *idleLease
	a, b  *affinityReplica
}

// newAffinityReplica builds one replica. Its provider first calls the Hold tool
// (the run parks there), then answers each later turn with "done".
func newAffinityReplica(t *testing.T, name string, c *affinityCluster, clock *awaitingLeaseClock, o affinityOptions) *affinityReplica {
	t.Helper()
	r := &affinityReplica{name: name, gate: newAffinityGate(), reqs: &affinityRequests{}}
	turns := []mockllm.Turn{
		mockllm.ToolCallTurn(call("hold-1", "Hold", `{}`)),
		mockllm.TextTurn("done"),
		mockllm.ToolCallTurn(call("hold-2", "Hold", `{}`)),
		mockllm.TextTurn("done"),
	}
	rules := permpolicy.AllowAllFloorRules()
	if o.ask {
		// No rules: the mutating Change tool asks, and the run parks on the ask.
		turns = []mockllm.Turn{mockllm.ToolCallTurn(call("change-1", "Change", `{}`)), mockllm.TextTurn("done")}
		rules = nil
	}
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(r.reqs.observe)}, turns...)
	catalog := tool.NewCatalog()
	catalog.MustRegister(r.gate)
	catalog.MustRegister(affinityChangeTool{})
	capability := server.NewSessionMutationCapability(true)
	engine := agent.NewEngine(agent.Deps{
		LLM:         llm,
		Catalog:     catalog,
		Policy:      permpolicy.NewPolicy(rules, nil),
		Model:       "test-model",
		Interactive: true,
		Store:       capability.GuardStore(c.store),
		EnableSteer: true,
	})
	svc, err := newPlacementTestService(server.Config{
		Engine:               engine,
		Store:                c.store,
		EventLog:             c.log,
		SessionLease:         c.lease,
		LeaseOwner:           name,
		LeaseTTL:             idleTTL,
		LeaseRenewInterval:   time.Hour, // the fake clock never moves, so the renewer never needs to tick
		MutationCapability:   capability,
		Now:                  clock.Now,
		LeaseReleaseWhenIdle: o.release,
	})
	if err != nil {
		t.Fatalf("new service %s: %v", name, err)
	}
	r.svc = svc
	r.http = httptest.NewServer(server.NewHTTPHandler(svc))
	t.Cleanup(r.http.Close)
	client, closeGRPC := dialGRPC(t, svc)
	r.grpc = client
	t.Cleanup(closeGRPC)
	// Cleanups run last-registered first. A test that fails while a run is live
	// (held in the tool or parked on an ask) opens the gate, then closes the
	// Service, which cancels the run, so the HTTP server's Close does not wait
	// on an open prompt stream.
	t.Cleanup(svc.Close)
	t.Cleanup(r.gate.open)
	return r
}

// affinityOptions configures both replicas of a cluster.
type affinityOptions struct {
	release bool // Config.LeaseReleaseWhenIdle
	ask     bool // the first turn calls a tool that asks for permission
}

func newAffinityCluster(t *testing.T, o affinityOptions) *affinityCluster {
	t.Helper()
	clock := newIdleClock()
	c := &affinityCluster{
		store: memstore.New(),
		log:   memstore.NewEventLog(),
		lease: newIdleLease(memlease.New(clock, idleTTL)),
	}
	c.a = newAffinityReplica(t, "replica-a", c, clock, o)
	c.b = newAffinityReplica(t, "replica-b", c, clock, o)
	return c
}

// affinityCtx carries the session affinity header, as official clients send it.
func affinityCtx(ctx context.Context, id session.SessionID) context.Context {
	return metadata.AppendToOutgoingContext(ctx, sessionaffinity.HeaderName, string(id))
}

// affinityHTTPAnswer is the part of an HTTP answer the contract is about.
type affinityHTTPAnswer struct {
	Status  int
	Code    string `json:"code"`
	Outcome string `json:"outcome"`
	RunID   string `json:"run_id"`
}

func affinityPost(t *testing.T, r *affinityReplica, id session.SessionID, path string, body any) affinityHTTPAnswer {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal %s body: %v", path, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), affinityWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.http.URL+"/v1/sessions/"+string(id)+path, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("POST %s on %s: %v", path, r.name, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(sessionaffinity.HeaderName, string(id))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s on %s: %v", path, r.name, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s answer on %s: %v", path, r.name, err)
	}
	out := affinityHTTPAnswer{Status: resp.StatusCode}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s answer on %s (%d %q): %v", path, r.name, resp.StatusCode, raw, err)
	}
	return out
}

func wantHTTPAnswer(t *testing.T, step string, got affinityHTTPAnswer, httpStatus int, code string) {
	t.Helper()
	if got.Status != httpStatus || got.Code != code {
		t.Fatalf("%s: HTTP %d code %q, want %d code %q", step, got.Status, got.Code, httpStatus, code)
	}
}

func wantGRPCAnswer(t *testing.T, step string, err error, code codes.Code, reason string) {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || err == nil {
		t.Fatalf("%s: err = %v, want gRPC %s %q", step, err, code, reason)
	}
	if st.Code() != code || errorCodeOf(t, st) != reason {
		t.Fatalf("%s: gRPC %s %q (%s), want %s %q", step, st.Code(), errorCodeOf(t, st), st.Message(), code, reason)
	}
}

// affinityPrompt starts a prompt on r over HTTP and returns a channel that
// yields the run's SSE events once the stream ends.
func affinityPrompt(t *testing.T, r *affinityReplica, id session.SessionID, text string) <-chan []*mecatlv1.Event {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequest(http.MethodPost, r.http.URL+"/v1/sessions/"+string(id)+"/prompt", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("prompt on %s: %v", r.name, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(sessionaffinity.HeaderName, string(id))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("prompt on %s: %v", r.name, err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("prompt on %s: HTTP %d %s", r.name, resp.StatusCode, raw)
	}
	done := make(chan []*mecatlv1.Event, 1)
	go func() {
		defer resp.Body.Close()
		// Decode off the test goroutine: report a decode error with Errorf, which is
		// safe here, and still deliver what was read so the caller never waits out
		// affinityWait.
		events, err := readAffinitySSE(bufio.NewReader(resp.Body))
		if err != nil {
			t.Errorf("prompt on %s: %v", r.name, err)
		}
		done <- events
	}()
	return done
}

// readAffinitySSE decodes the data lines of an SSE body until the stream ends and
// returns the first decode error instead of failing the test.
func readAffinitySSE(r *bufio.Reader) ([]*mecatlv1.Event, error) {
	var out []*mecatlv1.Event
	for {
		line, err := r.ReadString('\n')
		if data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data: "); ok {
			var ev mecatlv1.Event
			if jerr := json.Unmarshal([]byte(data), &ev); jerr != nil {
				return out, fmt.Errorf("decode SSE data %q: %w", data, jerr)
			}
			out = append(out, &ev)
		}
		if err != nil {
			return out, nil
		}
	}
}

func awaitAffinity[T any](t *testing.T, ch <-chan T, step string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(affinityWait):
		t.Fatalf("timed out waiting for %s", step)
		var zero T
		return zero
	}
}

func affinityStop(events []*mecatlv1.Event) string {
	for _, ev := range slices.Backward(events) {
		if ev.GetType() == string(session.EvResult) {
			return ev.GetResult().GetStop()
		}
	}
	return ""
}

// liveRunOn starts a prompt on r, waits until its run is parked in the Hold
// tool, and returns the run id and the stream's end.
func liveRunOn(t *testing.T, r *affinityReplica, id session.SessionID, text string) (string, <-chan []*mecatlv1.Event) {
	t.Helper()
	done := affinityPrompt(t, r, id, text)
	awaitAffinity(t, r.gate.entered, "the run on "+r.name+" to reach the Hold tool")
	run, ok := r.svc.LookupRun(id)
	if !ok {
		t.Fatalf("no live run registered on %s", r.name)
	}
	return run.RunID(), done
}

// sendExactControlsWantStale sends steer, cancel-steer and cancel for runID to r over
// HTTP and gRPC and requires each to answer stale_run_control: HTTP 409 and
// gRPC ABORTED.
func sendExactControlsWantStale(t *testing.T, r *affinityReplica, id session.SessionID, runID, steerText, where string) {
	t.Helper()
	wantHTTPAnswer(t, "HTTP steer "+where, affinityPost(t, r, id, "/controls/steer",
		map[string]string{"expected_run_id": runID, "text": steerText}), http.StatusConflict, "stale_run_control")
	wantHTTPAnswer(t, "HTTP cancel-steer "+where, affinityPost(t, r, id, "/controls/cancel-steer",
		map[string]string{"expected_run_id": runID}), http.StatusConflict, "stale_run_control")
	wantHTTPAnswer(t, "HTTP cancel "+where, affinityPost(t, r, id, "/controls/cancel",
		map[string]string{"expected_run_id": runID}), http.StatusConflict, "stale_run_control")

	ctx, cancel := context.WithTimeout(affinityCtx(context.Background(), id), affinityWait)
	defer cancel()
	_, err := r.grpc.SteerRun(ctx, &mecatlv1.SteerRunRequest{SessionId: string(id), ExpectedRunId: runID, Text: steerText})
	wantGRPCAnswer(t, "gRPC SteerRun "+where, err, codes.Aborted, "stale_run_control")
	_, err = r.grpc.CancelRunSteer(ctx, &mecatlv1.CancelRunSteerRequest{SessionId: string(id), ExpectedRunId: runID})
	wantGRPCAnswer(t, "gRPC CancelRunSteer "+where, err, codes.Aborted, "stale_run_control")
	_, err = r.grpc.CancelRun(ctx, &mecatlv1.CancelRunRequest{SessionId: string(id), ExpectedRunId: runID})
	wantGRPCAnswer(t, "gRPC CancelRun "+where, err, codes.Aborted, "stale_run_control")
}

// promptWantLeasedElsewhere requires a prompt on r to be refused with
// session_leased_elsewhere over HTTP (409) and over a gRPC Converse stream
// (FAILED_PRECONDITION), and to leave no run registered on r.
func promptWantLeasedElsewhere(t *testing.T, r *affinityReplica, id session.SessionID, where string) {
	t.Helper()
	wantHTTPAnswer(t, "HTTP prompt "+where, affinityPost(t, r, id, "/prompt",
		map[string]string{"text": "intrude"}), http.StatusConflict, "session_leased_elsewhere")

	ctx, cancel := context.WithTimeout(affinityCtx(context.Background(), id), affinityWait)
	defer cancel()
	stream, err := r.grpc.Converse(ctx)
	if err != nil {
		t.Fatalf("Converse on %s: %v", r.name, err)
	}
	if err := stream.Send(&mecatlv1.ConverseRequest{Kind: &mecatlv1.ConverseRequest_Prompt{
		Prompt: &mecatlv1.Prompt{SessionId: string(id), Text: "intrude"},
	}}); err != nil {
		t.Fatalf("Converse prompt send on %s: %v", r.name, err)
	}
	_, err = stream.Recv()
	wantGRPCAnswer(t, "gRPC Converse prompt "+where, err, codes.FailedPrecondition, "session_leased_elsewhere")
	if _, ok := r.svc.LookupRun(id); ok {
		t.Fatalf("a refused prompt %s left a run registered on %s", where, r.name)
	}
}

func transcriptUserTexts(t *testing.T, store port.SessionStore, id session.SessionID) []string {
	t.Helper()
	sess, err := store.Load(context.Background(), id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return steerUserTexts(sess)
}

// TestAffinityRunControlsOnOtherReplica pins every answer B gives while A runs
// the run, and that none of them reaches A's run. The answers do not depend on
// LeaseReleaseWhenIdle while the run is live, so both settings run the same steps.
func TestAffinityRunControlsOnOtherReplica(t *testing.T) {
	for _, release := range []bool{false, true} {
		name := "release-when-idle-off"
		if release {
			name = "release-when-idle-on"
		}
		t.Run(name, func(t *testing.T) {
			c := newAffinityCluster(t, affinityOptions{release: release})
			sess, err := c.a.svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			id := sess.ID
			runID, done := liveRunOn(t, c.a, id, "work")

			// A steer sent to A, the replica that runs the run, is accepted. It stays
			// pending until the tool returns.
			if got := affinityPost(t, c.a, id, "/controls/steer", map[string]string{"expected_run_id": runID, "text": "steer via A"}); got.Status != http.StatusOK || got.Outcome != "accepted" || got.RunID != runID {
				t.Fatalf("HTTP steer on A = %+v, want 200 accepted for %s", got, runID)
			}

			// The three exact controls sent to B answer stale_run_control on both
			// transports, although the run is live on A.
			sendExactControlsWantStale(t, c.b, id, runID, "steer via B", "on B while A runs the run")

			// A prompt sent to B is refused while A holds the lease.
			promptWantLeasedElsewhere(t, c.b, id, "on B while A runs the run")

			// A steer without a run id cannot reach B over the wire: a Converse
			// stream must start with a prompt or a retry.
			ctx, cancel := context.WithTimeout(affinityCtx(context.Background(), id), affinityWait)
			defer cancel()
			stream, err := c.b.grpc.Converse(ctx)
			if err != nil {
				t.Fatalf("Converse on B: %v", err)
			}
			if err := stream.Send(&mecatlv1.ConverseRequest{Kind: &mecatlv1.ConverseRequest_Steer{Steer: &mecatlv1.Steer{Text: "steer via B stream"}}}); err != nil {
				t.Fatalf("Converse steer send on B: %v", err)
			}
			if _, err := stream.Recv(); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("Converse opened with a steer on B = %v, want INVALID_ARGUMENT", err)
			}
			// Service.Steer without a run id, the routing call behind the Converse
			// steer frame, would promote the steer into a new run on B. The run
			// entry refuses it because A holds the lease, and B registers no run.
			if _, promoted, run, err := c.b.svc.Steer(context.Background(), id, "steer via B unqualified", nil, "", ""); !errors.Is(err, server.ErrSessionLeasedElsewhere) || promoted || run != nil {
				t.Fatalf("Service.Steer without a run id on B = (promoted %v, run %v, %v), want ErrSessionLeasedElsewhere", promoted, run != nil, err)
			}
			if _, ok := c.b.svc.LookupRun(id); ok {
				t.Fatal("an unqualified steer on B registered a run on B")
			}

			// The durable event log is shared, so B can read the live run's events
			// from it: a gRPC watch on B sees A's tool call.
			watch, err := c.b.grpc.WatchSessionEvents(ctx, &mecatlv1.WatchSessionEventsRequest{SessionId: string(id)})
			if err != nil {
				t.Fatalf("WatchSessionEvents on B: %v", err)
			}
			for {
				env, err := watch.Recv()
				if err != nil {
					t.Fatalf("WatchSessionEvents on B ended before A's tool call: %v", err)
				}
				if env.GetEvent().GetType() == string(session.EvToolCall) {
					break
				}
			}

			// The HTTP watch route on B follows the same log.
			if !affinityHTTPWatchSees(t, c.b, id, string(session.EvToolCall)) {
				t.Fatal("HTTP watch on B ended before A's tool call")
			}

			// Let the run go on. Only A's steer reaches the next model request.
			c.a.gate.open()
			events := awaitAffinity(t, done, "A's run to end")
			if got := affinityStop(events); got != string(session.StopEndTurn) {
				t.Fatalf("A's run stop = %q, want %q: a control sent to B reached it", got, session.StopEndTurn)
			}
			requested := c.a.reqs.userTexts()
			if !slices.Contains(requested, "steer via A") {
				t.Fatalf("A's model requests carry user texts %q, want the steer sent to A", requested)
			}
			for _, text := range requested {
				if strings.Contains(text, "via B") {
					t.Fatalf("A's model requests carry %q, a steer sent to B", text)
				}
			}
			if got := c.b.reqs.userTexts(); len(got) != 0 {
				t.Fatalf("B's provider was called with %q, want no model request on B", got)
			}
			transcript := transcriptUserTexts(t, c.store, id)
			if !slices.Contains(transcript, "steer via A") {
				t.Fatalf("transcript user texts = %q, want the steer sent to A", transcript)
			}
			for _, text := range transcript {
				if strings.Contains(text, "via B") {
					t.Fatalf("transcript carries %q, a steer sent to B", text)
				}
			}
			// The HTTP and gRPC replays on B read the same log and hold A's terminal
			// result.
			replay := affinityGetEvents(t, c.b, id)
			if got := affinityStop(replay); got != string(session.StopEndTurn) {
				t.Fatalf("HTTP events replay on B ends with stop %q, want A's %q", got, session.StopEndTurn)
			}
			replayCtx, replayCancel := context.WithTimeout(affinityCtx(context.Background(), id), affinityWait)
			defer replayCancel()
			replayStream, err := c.b.grpc.StreamSessionEvents(replayCtx, &mecatlv1.StreamSessionEventsRequest{SessionId: string(id)})
			if err != nil {
				t.Fatalf("StreamSessionEvents on B: %v", err)
			}
			var grpcReplay []*mecatlv1.Event
			for {
				ev, err := replayStream.Recv()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("StreamSessionEvents on B: %v", err)
				}
				grpcReplay = append(grpcReplay, ev)
			}
			if got := affinityStop(grpcReplay); got != string(session.StopEndTurn) {
				t.Fatalf("gRPC events replay on B ends with stop %q, want A's %q", got, session.StopEndTurn)
			}
		})
	}
}

// affinityHTTPWatchSees follows GET /watch on r until an event of type want
// arrives, and reports whether it did before the stream ended or timed out.
func affinityHTTPWatchSees(t *testing.T, r *affinityReplica, id session.SessionID, want string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), affinityWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.http.URL+"/v1/sessions/"+string(id)+"/watch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(sessionaffinity.HeaderName, string(id))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET watch on %s: %v", r.name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET watch on %s: HTTP %d", r.name, resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if strings.Contains(line, `"type":"`+want+`"`) {
			return true
		}
		if err != nil {
			return false
		}
	}
}

func affinityGetEvents(t *testing.T, r *affinityReplica, id session.SessionID) []*mecatlv1.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), affinityWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.http.URL+"/v1/sessions/"+string(id)+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(sessionaffinity.HeaderName, string(id))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET events on %s: %v", r.name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET events on %s: HTTP %d", r.name, resp.StatusCode)
	}
	return parseSSE(t, bufio.NewReader(resp.Body))
}

// TestAffinityAfterRunSettles pins what each replica answers once A's run has
// settled. A steer, cancel-steer or cancel that names the settled run answers
// stale_run_control on both replicas whatever the setting. What differs is the
// next prompt: with LeaseReleaseWhenIdle off A keeps the lease and B refuses the
// prompt; with it on B takes the session over, and the run, with its controls,
// now lives on B.
func TestAffinityAfterRunSettles(t *testing.T) {
	t.Run("release-when-idle-off", func(t *testing.T) {
		c := newAffinityCluster(t, affinityOptions{})
		id, settled := settleOneRunOnA(t, c)

		sendExactControlsWantStale(t, c.a, id, settled, "settled steer", "on A after the run settled")
		sendExactControlsWantStale(t, c.b, id, settled, "settled steer", "on B after the run settled")
		if c.lease.free(t, id) {
			t.Fatal("lease is free after A's run settled with LeaseReleaseWhenIdle off")
		}
		promptWantLeasedElsewhere(t, c.b, id, "on B after A's run settled")
		// A still holds the lease, so its next prompt runs there.
		next, done := liveRunOn(t, c.a, id, "next on A")
		if next == settled {
			t.Fatalf("the next run on A reused the settled run id %q", next)
		}
		c.a.gate.open()
		if got := affinityStop(awaitAffinity(t, done, "A's second run to end")); got != string(session.StopEndTurn) {
			t.Fatalf("A's second run stop = %q", got)
		}
	})

	t.Run("release-when-idle-on", func(t *testing.T) {
		c := newAffinityCluster(t, affinityOptions{release: true})
		id, settled := settleOneRunOnA(t, c)

		waitIdleReleases(t, c.lease, 1)
		sendExactControlsWantStale(t, c.a, id, settled, "settled steer", "on A after the run settled")
		sendExactControlsWantStale(t, c.b, id, settled, "settled steer", "on B after the run settled")
		if !c.lease.free(t, id) {
			t.Fatal("lease is still held after A's run settled with LeaseReleaseWhenIdle on")
		}

		// B takes the session over: a prompt on B starts the next run there.
		moved, done := liveRunOn(t, c.b, id, "next on B")
		// Now B runs the run. Controls for it sent to A answer stale_run_control,
		// and a prompt sent to A is refused, the same answers B gave before.
		sendExactControlsWantStale(t, c.a, id, moved, "steer via A", "on A while B runs the run")
		promptWantLeasedElsewhere(t, c.a, id, "on A while B runs the run")
		if got := affinityPost(t, c.b, id, "/controls/steer", map[string]string{"expected_run_id": moved, "text": "steer via B"}); got.Status != http.StatusOK || got.Outcome != "accepted" {
			t.Fatalf("HTTP steer on B for B's run = %+v, want 200 accepted", got)
		}
		c.b.gate.open()
		if got := affinityStop(awaitAffinity(t, done, "B's run to end")); got != string(session.StopEndTurn) {
			t.Fatalf("B's run stop = %q", got)
		}
		if requested := c.b.reqs.userTexts(); !slices.Contains(requested, "steer via B") || slices.Contains(requested, "steer via A") {
			t.Fatalf("B's model requests carry user texts %q, want the steer sent to B only", requested)
		}
		want := []string{"first", "next on B", "steer via B"}
		if got := transcriptUserTexts(t, c.store, id); !slices.Equal(got, want) {
			t.Fatalf("transcript user texts = %q, want %q", got, want)
		}
	})
}

// settleOneRunOnA runs one prompt on A to its end and returns the session and
// the settled run's id.
func settleOneRunOnA(t *testing.T, c *affinityCluster) (session.SessionID, string) {
	t.Helper()
	sess, err := c.a.svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	runID, done := liveRunOn(t, c.a, sess.ID, "first")
	c.a.gate.open()
	if got := affinityStop(awaitAffinity(t, done, "A's run to end")); got != string(session.StopEndTurn) {
		t.Fatalf("A's run stop = %q", got)
	}
	if !eventually(affinityWait, func() bool { _, live := c.a.svc.LookupRun(sess.ID); return !live }) {
		t.Fatal("A's settled run is still registered")
	}
	c.a.gate.rearm()
	return sess.ID, runID
}

// TestAffinityCancelOnOtherReplicaWhileRunAwaitsAsk: while A's run waits on a
// permission ask, the stored session is awaiting and names A's run. B has no run
// registered, so a cancel sent to B answers no_active_run instead of
// stale_run_control. A steer and a cancel-steer sent to B still answer
// stale_run_control, and resolving the pending ask on B answers
// session_leased_elsewhere. A cancel sent to A cancels the run.
func TestAffinityCancelOnOtherReplicaWhileRunAwaitsAsk(t *testing.T) {
	c := newAffinityCluster(t, affinityOptions{ask: true})
	sess, err := c.a.svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	id := sess.ID
	done := affinityPrompt(t, c.a, id, "change it")
	if !eventually(affinityWait, func() bool {
		stored, err := c.store.Load(context.Background(), id)
		return err == nil && stored.State == session.StateAwaiting
	}) {
		t.Fatal("timed out waiting for A's run to park on the permission ask")
	}
	run, ok := c.a.svc.LookupRun(id)
	if !ok {
		t.Fatal("A's run waiting on the ask is not registered on A")
	}
	runID := run.RunID()

	wantHTTPAnswer(t, "HTTP cancel on B while A's run awaits an ask", affinityPost(t, c.b, id, "/controls/cancel",
		map[string]string{"expected_run_id": runID}), http.StatusConflict, "no_active_run")
	ctx, cancel := context.WithTimeout(affinityCtx(context.Background(), id), affinityWait)
	defer cancel()
	_, err = c.b.grpc.CancelRun(ctx, &mecatlv1.CancelRunRequest{SessionId: string(id), ExpectedRunId: runID})
	wantGRPCAnswer(t, "gRPC CancelRun on B while A's run awaits an ask", err, codes.FailedPrecondition, "no_active_run")
	wantHTTPAnswer(t, "HTTP steer on B while A's run awaits an ask", affinityPost(t, c.b, id, "/controls/steer",
		map[string]string{"expected_run_id": runID, "text": "steer via B"}), http.StatusConflict, "stale_run_control")
	wantHTTPAnswer(t, "HTTP cancel-steer on B while A's run awaits an ask", affinityPost(t, c.b, id, "/controls/cancel-steer",
		map[string]string{"expected_run_id": runID}), http.StatusConflict, "stale_run_control")
	stored, err := c.store.Load(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	ask, ok := stored.PendingAsk()
	if !ok {
		t.Fatal("the stored session awaiting A's run has no pending ask")
	}
	wantHTTPAnswer(t, "HTTP resolve-ask on B while A's run awaits that ask", affinityPost(t, c.b, id, "/controls/resolve-ask",
		map[string]string{"expected_run_id": runID, "ask_id": ask.AskID, "verdict": "deny"}), http.StatusConflict, "session_leased_elsewhere")
	_, err = c.b.grpc.ResolveRunAsk(ctx, &mecatlv1.ResolveRunAskRequest{
		SessionId: string(id), ExpectedRunId: runID, AskId: ask.AskID,
		Verdict: mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_DENY,
	})
	wantGRPCAnswer(t, "gRPC ResolveRunAsk on B while A's run awaits that ask", err, codes.FailedPrecondition, "session_leased_elsewhere")
	if live, ok := c.a.svc.LookupRun(id); !ok || live.RunID() != runID {
		t.Fatal("a control sent to B ended A's run")
	}

	if got := affinityPost(t, c.a, id, "/controls/cancel", map[string]string{"expected_run_id": runID}); got.Status != http.StatusOK || got.RunID != runID {
		t.Fatalf("HTTP cancel on A = %+v, want 200 for %s", got, runID)
	}
	if got := affinityStop(awaitAffinity(t, done, "A's cancelled run to end")); got != string(session.StopCancelled) {
		t.Fatalf("A's run stop after a cancel on A = %q, want %q", got, session.StopCancelled)
	}
}

// TestAffinityLiveStreamIsProcessLocal: StreamSessionLive delivers only what the
// replica it is connected to publishes. An event published on A reaches a live
// stream on A and never one on B, so a client must read a run on another replica
// from the durable log (WatchSessionEvents or the HTTP watch route).
func TestAffinityLiveStreamIsProcessLocal(t *testing.T) {
	c := newAffinityCluster(t, affinityOptions{})
	sess, err := c.a.svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	id := sess.ID
	ctx, cancel := context.WithTimeout(affinityCtx(context.Background(), id), affinityWait)
	defer cancel()
	open := func(r *affinityReplica) <-chan string {
		stream, err := r.grpc.StreamSessionLive(ctx, &mecatlv1.StreamSessionLiveRequest{SessionId: string(id)})
		if err != nil {
			t.Fatalf("StreamSessionLive on %s: %v", r.name, err)
		}
		texts := make(chan string, 64)
		go func() {
			defer close(texts)
			for {
				ev, err := stream.Recv()
				if err != nil {
					return
				}
				texts <- ev.GetText()
			}
		}()
		return texts
	}
	// publishUntil publishes marker on r until its stream yields it, since the
	// stream subscribes asynchronously, and returns the texts seen first.
	publishUntil := func(r *affinityReplica, texts <-chan string, marker string) []string {
		var seen []string
		deadline := time.After(affinityWait)
		for {
			r.svc.PublishSessionEvent(id, session.Event{Type: session.EvMessageDelta, Text: marker})
			select {
			case text, ok := <-texts:
				if !ok {
					t.Fatalf("live stream on %s ended before %q", r.name, marker)
				}
				seen = append(seen, text)
				if text == marker {
					return seen
				}
			case <-time.After(20 * time.Millisecond):
			case <-deadline:
				t.Fatalf("timed out waiting for %q on the live stream of %s", marker, r.name)
			}
		}
	}
	onA, onB := open(c.a), open(c.b)
	publishUntil(c.a, onA, "from A")
	publishUntil(c.b, onB, "B subscribed")
	// Both streams are subscribed now. Publish on A, then on B: if A's event could
	// reach B, B would see it before its own marker.
	c.a.svc.PublishSessionEvent(id, session.Event{Type: session.EvMessageDelta, Text: "from A again"})
	if seen := publishUntil(c.b, onB, "from B"); slices.ContainsFunc(seen, func(s string) bool { return strings.HasPrefix(s, "from A") }) {
		t.Fatalf("live stream on B received %q, an event published on A", seen)
	}
	// publishUntil may have left an extra "from A" buffered: read until the
	// post-subscribe event arrives, so the check fails if it never reached A.
	for deadlineA := time.After(affinityWait); ; {
		select {
		case got, ok := <-onA:
			if !ok {
				t.Fatal(`live stream on A ended before "from A again"`)
			}
			if got == "from A again" {
				return
			}
			if got != "from A" {
				t.Fatalf("live stream on A received %q, want A's own events", got)
			}
		case <-deadlineA:
			t.Fatal(`timed out waiting for "from A again" on the live stream of A`)
		}
	}
}

// TestAffinityUnqualifiedSteerFollowsTheLease: Service.Steer without a run id,
// the routing call behind a Converse steer frame, promotes the steer into a new
// run on a replica with no run of its own only when the lease is free. After A's
// run has settled, B refuses it while A keeps the lease (LeaseReleaseWhenIdle off) and
// runs it once A has released the lease (on).
func TestAffinityUnqualifiedSteerFollowsTheLease(t *testing.T) {
	for _, release := range []bool{false, true} {
		name := "release-when-idle-off"
		if release {
			name = "release-when-idle-on"
		}
		t.Run(name, func(t *testing.T) {
			c := newAffinityCluster(t, affinityOptions{release: release})
			id, _ := settleOneRunOnA(t, c)
			c.b.gate.open() // B's promoted run passes straight through the Hold tool

			_, promoted, run, err := c.b.svc.Steer(context.Background(), id, "steer via B", nil, "", "")
			if !release {
				if !errors.Is(err, server.ErrSessionLeasedElsewhere) || promoted || run != nil {
					t.Fatalf("Service.Steer on B with A holding the lease = (promoted %v, run %v, %v), want ErrSessionLeasedElsewhere", promoted, run != nil, err)
				}
				return
			}
			if err != nil || !promoted || run == nil {
				t.Fatalf("Service.Steer on B with the lease free = (promoted %v, run %v, %v), want a promoted run", promoted, run != nil, err)
			}
			stop := make(chan session.StopReason, 1)
			go func() { stop <- drainForResult(t, run) }()
			if got := awaitAffinity(t, stop, "B's promoted run to end"); got != session.StopEndTurn {
				t.Fatalf("B's promoted run stop = %q, want %q", got, session.StopEndTurn)
			}
			c.b.svc.FinishRun(id, run)
			if got, want := transcriptUserTexts(t, c.store, id), []string{"first", "steer via B"}; !slices.Equal(got, want) {
				t.Fatalf("transcript user texts = %q, want %q", got, want)
			}
		})
	}
}
