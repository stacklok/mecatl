package serverintegration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/identitybroker/adapter/auditsink"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/adapter/server/servertest"
)

// auditSecret is planted in every bearer; no record may hold it.
const auditSecret = "planted-signature-value"

// auditBearer returns an unsigned JWT for sub, as AS-1 would issue it with
// the company identity in sub_id; the test validator does not verify it.
func auditBearer(sub string) string {
	claims, _ := json.Marshal(map[string]any{"iss": "https://as1.example.com", "sub": "as1-" + sub, "client_id": "mecatui"})
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(claims) + "." + auditSecret
}

// auditValidator admits the bearers it knows, as the owners they name,
// and reports each one's token identity as AS-1 issued it, as the real
// validator does from the claims it verified.
type auditValidator map[string]*session.Principal

var _ server.TokenIdentityValidator = auditValidator{}

func (v auditValidator) ValidateTokenIdentity(ctx context.Context, bearer string) (*session.Principal, apiaudit.TokenIdentity, error) {
	p, err := v.Validate(ctx, bearer)
	if err != nil {
		return nil, apiaudit.TokenIdentity{}, err
	}
	return p, apiaudit.TokenIdentity{Issuer: "https://as1.example.com", Subject: "as1-" + p.Subject, ClientID: "mecatui", ID: "jti-" + p.Subject}, nil
}

func (v auditValidator) Validate(_ context.Context, bearer string) (*session.Principal, error) {
	if p, ok := v[bearer]; ok {
		return p, nil
	}
	return nil, server.ErrInvalidToken
}

// auditBuffer is a destination safe to read while records are written.
type auditBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *auditBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *auditBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.Contains(b.buf.String(), auditSecret) {
		t.Fatal("an audit record holds a bearer")
	}
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(b.buf.Bytes()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("audit line %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func field(l map[string]any, path ...string) any {
	var v any = l
	for _, k := range path {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

var (
	auditAlice = &session.Principal{Issuer: "https://idp.example.com", Subject: "alice", GrantType: session.GrantTypeUser}
	auditBob   = &session.Principal{Issuer: "https://idp.example.com", Subject: "bob", GrantType: session.GrantTypeUser}
)

// TestMecak8sRecordsRequestsAndOwnershipChecks pins mecak8s's own event
// families through the real interceptors and Service: each request is
// recorded with the owner and the token's own subject, a refused one with no
// one, and each session ownership check with the request it served.
func TestMecak8sRecordsRequestsAndOwnershipChecks(t *testing.T) {
	buf := &auditBuffer{}
	rec := apiaudit.New(auditsink.New(buf, auditsink.Origin{}), apiaudit.Origin{}, nil)
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine: agent.NewEngine(agent.Deps{
			LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Model: "test-model",
		}),
		Store:             memstore.New(),
		EventLog:          memstore.NewEventLog(),
		Now:               func() time.Time { return time.Unix(0, 0) },
		OwnershipEnforced: true,
		Audit:             rec,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	auth := server.NewAuthenticator(server.SecurityConfig{
		Validator: auditValidator{auditBearer("alice"): auditAlice, auditBearer("bob"): auditBob},
		Audit:     rec,
	})
	client, cleanup := servertest.DialGRPCSecure(t, svc, auth)
	defer cleanup()

	alice := servertest.BearerCtx(t.Context(), auditBearer("alice"))
	created, err := client.CreateSession(alice, &mecatlv1.CreateSessionRequest{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id := created.GetSessionId()
	if _, err := client.GetSession(alice, &mecatlv1.GetSessionRequest{SessionId: id}); err != nil {
		t.Fatalf("Alice's GetSession: %v", err)
	}
	if _, err := client.GetSession(servertest.BearerCtx(t.Context(), auditBearer("bob")), &mecatlv1.GetSessionRequest{SessionId: id}); status.Code(err) != codes.NotFound {
		t.Fatalf("Bob's GetSession = %v, want NotFound", err)
	}
	// A bearer the validator refuses, though its claims decode: the record
	// must name no one from them.
	if _, err := client.GetSession(servertest.BearerCtx(t.Context(), auditBearer("mallory")), &mecatlv1.GetSessionRequest{SessionId: id}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("refused GetSession = %v, want Unauthenticated", err)
	}
	// A stream's ownership check names the stream's request.
	stream, err := client.StreamSessionEvents(alice, &mecatlv1.StreamSessionEventsRequest{SessionId: id})
	if err != nil {
		t.Fatalf("StreamSessionEvents: %v", err)
	}
	for {
		if _, err := stream.Recv(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("StreamSessionEvents: %v", err)
			}
			break
		}
	}
	rec.Close(t.Context())

	requests := map[string]map[string]any{}
	var checks []map[string]any
	var getRequests []map[string]any
	var streamRequest string
	for _, l := range buf.lines(t) {
		switch l["type"] {
		case apiaudit.TypeAPIRequest:
			requests[l["audit_id"].(string)] = l
			switch field(l, "target", "method") {
			case mecatlv1.HarnessService_GetSession_FullMethodName:
				getRequests = append(getRequests, l)
			case mecatlv1.HarnessService_StreamSessionEvents_FullMethodName:
				streamRequest = l["audit_id"].(string)
			}
		case apiaudit.TypeSessionOwnershipCheck:
			checks = append(checks, l)
		}
	}
	if len(requests) != 5 || len(getRequests) != 3 || streamRequest == "" {
		t.Fatalf("%d requests recorded (%d GetSession, stream %q), want 5 (3, one stream)", len(requests), len(getRequests), streamRequest)
	}
	for i, want := range []struct {
		outcome, owner, user, code string
	}{
		{"success", "alice", "as1-alice", ""},
		{"success", "bob", "as1-bob", ""},
		{"denied", "", "", "bearer_rejected"},
	} {
		l := getRequests[i]
		if l["outcome"] != want.outcome || field(l, "subjects", "owner_id") != nilIfEmpty(want.owner) ||
			field(l, "subjects", "user_id") != nilIfEmpty(want.user) || field(l, "data", "code") != nilIfEmpty(want.code) ||
			field(l, "data", "transport") != "grpc" {
			t.Errorf("GetSession request %d = %v, want %+v", i, l, want)
		}
		if want.owner != "" && (field(l, "subjects", "user_client_id") != "mecatui" || field(l, "metadata", "extra", auditsink.ExtraProvenance, "user_id") != "verified" ||
			field(l, "data", "access_token", "jti") != "jti-"+want.owner) {
			t.Errorf("GetSession request %d names no verified client or token: %v", i, l)
		}
		if subjects, _ := field(l, "subjects").(map[string]any); want.owner == "" && len(subjects) != 0 {
			t.Errorf("refused GetSession request names %v", field(l, "subjects"))
		}
	}
	// Alice's requests each check her session, her stream included; Bob's
	// get is refused. The refused request never reached a check.
	var outcomes []string
	streamChecked := false
	for _, c := range checks {
		req := requests[field(c, "data", "api_request").(string)]
		if req == nil || field(c, "target", "name") != id || field(c, "subjects", "owner_id") != field(req, "subjects", "owner_id") {
			t.Errorf("check %v does not match the request it names (%v)", c, req)
		}
		streamChecked = streamChecked || field(c, "data", "api_request") == streamRequest
		outcomes = append(outcomes, field(c, "subjects", "owner_id").(string)+":"+c["outcome"].(string))
	}
	if !slices.Contains(outcomes, "alice:success") || !slices.Contains(outcomes, "bob:denied") ||
		slices.Contains(outcomes, "alice:denied") || slices.Contains(outcomes, "bob:success") {
		t.Fatalf("ownership checks = %v, want Alice's passed and Bob's refused", outcomes)
	}
	if !streamChecked {
		t.Fatalf("no ownership check names the stream's request %s", streamRequest)
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// failingValidator fails every validation with err.
type failingValidator struct{ err error }

func (v failingValidator) Validate(context.Context, string) (*session.Principal, error) {
	return nil, v.err
}

// TestHTTPRequestsAreRecordedWithTheirVerdict pins the HTTP edge's records:
// admitted with the caller and the record on the handler's context; refused
// with no one, though the bearer's claims decode; rate limited naming the
// verified caller; and unchecked when the identity provider is unavailable
// or the caller ended the request.
func TestHTTPRequestsAreRecordedWithTheirVerdict(t *testing.T) {
	alice := auditValidator{auditBearer("alice"): auditAlice}
	for _, tc := range []struct {
		name     string
		config   server.SecurityConfig
		bearer   string
		requests int
		outcome  string
		code     string
		owner    any
	}{
		{"admitted", server.SecurityConfig{Validator: alice}, auditBearer("alice"), 1, "success", "", "alice"},
		{"refused", server.SecurityConfig{Validator: auditValidator{}}, auditBearer("alice"), 1, "denied", "bearer_rejected", nil},
		{"static token refused", server.SecurityConfig{AuthToken: "static"}, auditBearer("alice"), 1, "denied", "bearer_rejected", nil},
		{"rate limited", server.SecurityConfig{Validator: alice, RateLimit: 0.001, RateBurst: 1}, auditBearer("alice"), 2, "denied", "rate_limited", "alice"},
		{"unavailable", server.SecurityConfig{Validator: failingValidator{server.ErrIdentityUnavailable}}, auditBearer("alice"), 1, "error", "identity_unavailable", nil},
		{"canceled", server.SecurityConfig{Validator: failingValidator{context.Canceled}}, auditBearer("alice"), 1, "error", "canceled", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := &auditBuffer{}
			rec := apiaudit.New(auditsink.New(buf, auditsink.Origin{}), apiaudit.Origin{}, nil)
			tc.config.Audit = rec
			auth := server.NewAuthenticator(tc.config)
			var seen string
			handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = apiaudit.RequestRecord(r.Context())
				w.WriteHeader(http.StatusNoContent)
			}))
			for range tc.requests {
				req := httptest.NewRequest(http.MethodGet, "/v1/sessions?q=1", nil)
				req.RemoteAddr = "10.0.0.9:4000"
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
				handler.ServeHTTP(httptest.NewRecorder(), req)
			}
			rec.Close(t.Context())
			lines := buf.lines(t)
			if len(lines) != tc.requests {
				t.Fatalf("%d records, want %d", len(lines), tc.requests)
			}
			l := lines[len(lines)-1]
			if subjects, _ := field(l, "subjects").(map[string]any); tc.owner == nil && len(subjects) != 0 {
				t.Fatalf("a request refused before verification names %v", field(l, "subjects"))
			}
			if l["outcome"] != tc.outcome || field(l, "data", "code") != nilIfEmpty(tc.code) || field(l, "subjects", "owner_id") != tc.owner ||
				field(l, "target", "method") != "GET" || field(l, "target", "endpoint") != "/v1/sessions" || field(l, "source", "value") != "10.0.0.9:4000" {
				t.Fatalf("record = %v", l)
			}
			if tc.outcome == "success" && seen != l["audit_id"] {
				t.Fatalf("handler saw request record %q, want %v", seen, l["audit_id"])
			}
		})
	}
}
