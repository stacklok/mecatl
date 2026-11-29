package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// auditSecret is planted in every bearer; no record may hold it.
const auditSecret = "planted-signature-value"

// auditBearer returns an unsigned JWT for sub, as AS-1 would issue it with
// the company identity in sub_id; the test validator does not verify it.
func auditBearer(sub string) string {
	claims, _ := json.Marshal(map[string]any{"iss": "https://as1.example.com", "sub": "as1-" + sub, "client_id": "mecatui"})
	return "e30." + base64.RawURLEncoding.EncodeToString(claims) + "." + auditSecret
}

// auditValidator admits the bearers it knows, as the owners they name.
type auditValidator map[string]*session.Principal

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
	svc, err := newPlacementTestService(server.Config{
		Engine: agent.NewEngine(agent.Deps{
			LLM: mockllm.New(), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(allowRules(), nil), Model: "test-model",
		}),
		Store:             memstore.New(),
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
	client, cleanup := dialGRPCSecure(t, svc, auth)
	defer cleanup()

	alice := bearerCtx(t.Context(), auditBearer("alice"))
	created, err := client.CreateSession(alice, &mecatlv1.CreateSessionRequest{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id := created.GetSessionId()
	if _, err := client.GetSession(alice, &mecatlv1.GetSessionRequest{SessionId: id}); err != nil {
		t.Fatalf("Alice's GetSession: %v", err)
	}
	if _, err := client.GetSession(bearerCtx(t.Context(), auditBearer("bob")), &mecatlv1.GetSessionRequest{SessionId: id}); status.Code(err) != codes.NotFound {
		t.Fatalf("Bob's GetSession = %v, want NotFound", err)
	}
	if _, err := client.GetSession(bearerCtx(t.Context(), "forged."+auditSecret), &mecatlv1.GetSessionRequest{SessionId: id}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("forged GetSession = %v, want Unauthenticated", err)
	}
	rec.Close(t.Context())

	requests := map[string]map[string]any{}
	var checks []map[string]any
	var getRequests []map[string]any
	for _, l := range buf.lines(t) {
		switch l["type"] {
		case apiaudit.TypeAPIRequest:
			requests[l["audit_id"].(string)] = l
			if field(l, "target", "method") == mecatlv1.HarnessService_GetSession_FullMethodName {
				getRequests = append(getRequests, l)
			}
		case apiaudit.TypeSessionOwnership:
			checks = append(checks, l)
		}
	}
	if len(requests) != 4 || len(getRequests) != 3 {
		t.Fatalf("%d requests recorded (%d GetSession), want 4 (3)", len(requests), len(getRequests))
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
		if want.owner != "" && (field(l, "subjects", "user_client_id") != "mecatui" || field(l, "metadata", "extra", auditsink.ExtraProvenance, "user_id") != "verified") {
			t.Errorf("GetSession request %d names no verified client: %v", i, l)
		}
	}
	// Alice's create and get each check her session; Bob's get is refused.
	// The forged request never reached a check.
	var outcomes []string
	for _, c := range checks {
		req := requests[field(c, "data", "api_request").(string)]
		if req == nil || field(c, "target", "name") != id || field(c, "subjects", "owner_id") != field(req, "subjects", "owner_id") {
			t.Errorf("check %v does not match the request it names (%v)", c, req)
		}
		outcomes = append(outcomes, field(c, "subjects", "owner_id").(string)+":"+c["outcome"].(string))
	}
	if !containsAll(outcomes, "alice:success", "bob:denied") || containsAny(outcomes, "alice:denied", "bob:success") {
		t.Fatalf("ownership checks = %v, want Alice's passed and Bob's refused", outcomes)
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func containsAll(set []string, want ...string) bool {
	for _, w := range want {
		if !containsAny(set, w) {
			return false
		}
	}
	return true
}

func containsAny(set []string, want ...string) bool {
	for _, s := range set {
		for _, w := range want {
			if s == w {
				return true
			}
		}
	}
	return false
}

// unavailableValidator reports the identity provider unreachable.
type unavailableValidator struct{}

func (unavailableValidator) Validate(context.Context, string) (*session.Principal, error) {
	return nil, errors.Join(server.ErrIdentityUnavailable)
}

// TestHTTPRequestsAreRecordedWithTheirVerdict pins the HTTP edge's records:
// admitted with the caller and the record on the handler's context, refused
// with no one, and unchecked when the identity provider is unavailable.
func TestHTTPRequestsAreRecordedWithTheirVerdict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		validator server.PrincipalValidator
		bearer    string
		outcome   string
		code      string
		owner     any
	}{
		{"admitted", auditValidator{auditBearer("alice"): auditAlice}, auditBearer("alice"), "success", "", "alice"},
		{"refused", auditValidator{}, auditBearer("alice"), "denied", "bearer_rejected", nil},
		{"unavailable", unavailableValidator{}, auditBearer("alice"), "error", "identity_unavailable", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := &auditBuffer{}
			rec := apiaudit.New(auditsink.New(buf, auditsink.Origin{}), apiaudit.Origin{}, nil)
			auth := server.NewAuthenticator(server.SecurityConfig{Validator: tc.validator, Audit: rec})
			var seen string
			handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = apiaudit.RequestRecord(r.Context())
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodGet, "/v1/sessions?q=1", nil)
			req.RemoteAddr = "10.0.0.9:4000"
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
			handler.ServeHTTP(httptest.NewRecorder(), req)
			rec.Close(t.Context())
			lines := buf.lines(t)
			if len(lines) != 1 {
				t.Fatalf("%d records, want 1", len(lines))
			}
			l := lines[0]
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
