package identitybrokerintegration_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/conformance"
	"github.com/stacklok/mecatl/identitybroker/lineage"
)

// Most helpers here are copies of the broker module's test helpers of the
// same names, which the broker's own tests keep using. decisionRecorder is
// not: unlike the broker's, it does not wait for queued records, so a test
// reads them after closeBroker. cloneOpen, closeBroker, refreshTokens and
// testClockSkew are this package's own.

var (
	testWorkload = identitybroker.Workload{Name: "system:serviceaccount:mecatl:mecak8s"}
	testOwner    = identitybroker.Owner{Issuer: "https://login.example.com", Subject: "alice-204"}
)

const (
	openHost        = "hostS42"
	openIncarnation = "inc_abcdefghijklmnopqrstuvwxya"
	// as1RefreshPrefix starts every refresh token AS-1 issues, so an error
	// can be checked for one the test never saw.
	as1RefreshPrefix = "ory_rt_"
	// waitLimit bounds every wait on another goroutine.
	waitLimit = 10 * time.Second
	// testClockSkew is the clock skew the test brokers configure, the broker
	// module's tests' identitybroker.ClockSkew.
	testClockSkew = 30 * time.Second
)

const testSchedule = "sch-nightly-7"

// testDigest is testSchedule's digest as the tests set it up, and as its
// runs carry it.
var testDigest = identitybroker.ScheduleDigest{Version: "1", Value: "sha256-0f1e2d3c"}

// listedTool is the tool the tests' setups list on each server, the one
// their calls name.
const listedTool = "pull_request_read"

// listedTools returns servers each listing listedTool.
func listedTools(servers ...string) map[string][]string {
	listed := map[string][]string{}
	for _, server := range servers {
		listed[server] = []string{listedTool}
	}
	return listed
}

// newBroker returns a broker with its own signing key and opts.
func newBroker(t *testing.T, opts ...identitybroker.Option) *identitybroker.Broker {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("test key: %v", err)
	}
	b, err := identitybroker.New(identitybroker.Config{
		TrustDomain:        "agents.example.com",
		Audience:           "https://broker.example.com",
		CredentialLifetime: 5 * time.Minute,
		ClockSkew:          testClockSkew,
	}, conformance.Definitions(), key, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return b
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

// mainAgent is the registration of s's main agent.
func mainAgent(s identitybroker.Session) identitybroker.RegisterAgentRequest {
	return identitybroker.RegisterAgentRequest{
		SessionID: s.ID, HostSessionID: s.HostSessionID, Owner: s.Owner, Incarnation: s.Incarnation,
		Definition: conformance.MainDefinition,
	}
}

func findSession(t *testing.T, b *identitybroker.Broker, host string) (identitybroker.Session, bool) {
	t.Helper()
	s, ok, err := b.FindSession(context.Background(), testWorkload, identitybroker.FindSessionRequest{RootHostSessionID: host})
	if err != nil {
		t.Fatalf("FindSession: %v", err)
	}
	return s, ok
}

// wantError fails t unless err is an *identitybroker.Error with code and
// reason, and carries none of secrets and no AS-1 refresh token.
func wantError(t *testing.T, err error, code identitybroker.Code, reason identitybroker.Reason, secrets ...identitybroker.Token) {
	t.Helper()
	var e *identitybroker.Error
	if !errors.As(err, &e) || e.Code != code || e.Reason != reason {
		t.Fatalf("error = %v, want %s %q", err, code, reason)
	}
	if strings.Contains(err.Error(), as1RefreshPrefix) {
		t.Fatalf("error %q discloses a refresh token", err)
	}
	for _, s := range secrets {
		if !s.IsZero() && strings.Contains(err.Error(), s.Value()) {
			t.Fatalf("error %q discloses a token", err)
		}
	}
}

// wantDetail fails t unless err's detail contains want.
func wantDetail(t *testing.T, err error, want string) {
	t.Helper()
	var e *identitybroker.Error
	if !errors.As(err, &e) || !strings.Contains(e.Detail, want) {
		t.Fatalf("error = %v, want detail containing %q", err, want)
	}
}

// receive returns the next value from ch, failing t after waitLimit.
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitLimit):
		t.Fatalf("no result within %v", waitLimit)
		panic("unreachable")
	}
}

// decisionRecorder is the tests' Recorder: it holds in memory the records
// the tests read back, the broker module's MemoryRecorder narrowed to them.
// It accepts every record. Its methods are safe for concurrent use. The
// broker sends its accepted opens, ID-JAG records, and successful decisions
// before the call returns, and queues its refusals and closes; a test that
// reads a queued record closes the broker first (harnessFixture.closeBroker),
// which sends them all.
type decisionRecorder struct {
	mu        sync.Mutex
	opens     []identitybroker.SessionOpenRecord
	idjags    []identitybroker.IDJAGRecord
	decisions []identitybroker.DecisionRecord
}

func newDecisionRecorder() *decisionRecorder { return &decisionRecorder{} }

// Record implements identitybroker.Recorder. It keeps a copy of rec.
func (r *decisionRecorder) Record(_ context.Context, rec identitybroker.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch rec := rec.(type) {
	case *identitybroker.SessionOpenRecord:
		r.opens = append(r.opens, cloneOpen(*rec))
	case *identitybroker.IDJAGRecord:
		r.idjags = append(r.idjags, *rec)
	case *identitybroker.DecisionRecord:
		r.decisions = append(r.decisions, *rec)
	}
	return nil
}

// cloneOpen returns a copy of r that shares no memory with it.
func cloneOpen(r identitybroker.SessionOpenRecord) identitybroker.SessionOpenRecord {
	if r.User != nil {
		u := *r.User
		r.User = &u
	}
	if r.Replaced != nil {
		g := *r.Replaced
		r.Replaced = &g
	}
	if r.Schedule != nil {
		s := *r.Schedule
		r.Schedule = &s
	}
	return r
}

// Opens returns a copy of the session open records, oldest first.
func (r *decisionRecorder) Opens() []identitybroker.SessionOpenRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]identitybroker.SessionOpenRecord, len(r.opens))
	for i := range r.opens {
		out[i] = cloneOpen(r.opens[i])
	}
	return out
}

// IDJAGs returns a copy of the ID-JAG records, oldest first.
func (r *decisionRecorder) IDJAGs() []identitybroker.IDJAGRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.idjags)
}

// Decisions returns a copy of the decision records, oldest first.
func (r *decisionRecorder) Decisions() []identitybroker.DecisionRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.decisions)
}

// closeBroker closes f's broker, which sends every record it queued, its
// refusals and closes, so a test reads them all. It is a test's last use of
// the broker but for calls that queue nothing.
func (f *harnessFixture) closeBroker(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*waitLimit)
	defer cancel()
	if err := f.b.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// refreshTokens returns the refresh tokens AS-1 issued the broker, at
// session opens and schedule setups, in the token exchanges that are not
// for an ID-JAG, oldest first.
func (f *harnessFixture) refreshTokens() []string {
	var out []string
	for _, r := range requests(f.as1, "") {
		if r.GrantType == "urn:ietf:params:oauth:grant-type:token-exchange" && r.IssuedToken != "" {
			out = append(out, r.IssuedToken)
		}
	}
	return out
}

// auditLines is an audit destination the tests read back.
type auditLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (a *auditLines) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.buf.Write(p)
}

func (a *auditLines) bytes() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return bytes.Clone(a.buf.Bytes())
}

// walk walks lines from start.
func walk(t *testing.T, lines []byte, start lineage.Start) lineage.Trail {
	t.Helper()
	x := lineage.NewIndex()
	if err := x.Read(bytes.NewReader(lines)); err != nil {
		t.Fatalf("Read: %v", err)
	}
	trail, err := x.Trace(start)
	if err != nil {
		t.Fatalf("Trace(%+v): %v", start, err)
	}
	return trail
}

// decisionToken returns the gateway token jti decision id names.
func decisionToken(t *testing.T, lines []byte, id string) string {
	t.Helper()
	for line := range bytes.Lines(lines) {
		var ev struct {
			AuditID string `json:"audit_id"`
			Data    struct {
				GatewayToken struct {
					ID string `json:"jti"`
				} `json:"gateway_token"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.AuditID == id && ev.Data.GatewayToken.ID != "" {
			return ev.Data.GatewayToken.ID
		}
	}
	t.Fatalf("no decision %s with a gateway token", id)
	return ""
}
