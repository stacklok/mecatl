package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/sessnap"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// fakeAS1 is AS-1's token endpoint as the identity broker's session open uses
// it: it converts each access token into a refresh token, or refuses with the
// configured error.
type fakeAS1 struct {
	mu     sync.Mutex
	refuse error
	calls  int
	// during, when set, runs inside each exchange without a.mu held, as
	// something landing while AS-1 answers.
	during func()
}

func (a *fakeAS1) Exchange(_ context.Context, req identitybroker.TokenExchange) (identitybroker.TokenExchangeResult, error) {
	a.mu.Lock()
	during := a.during
	a.mu.Unlock()
	if during != nil {
		during()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if a.refuse != nil {
		return identitybroker.TokenExchangeResult{}, a.refuse
	}
	expires := time.Now().Add(time.Hour)
	if !req.Grant.ExpiresAt.IsZero() && req.Grant.ExpiresAt.Before(expires) {
		expires = req.Grant.ExpiresAt
	}
	return identitybroker.TokenExchangeResult{
		RefreshToken:    identitybroker.NewToken(fmt.Sprintf("refresh-%d", a.calls)),
		IssuedTokenType: identitybroker.TokenTypeRefreshToken,
		Grants:          []identitybroker.ExchangeGrant{{Type: identitybroker.ExchangeGrantType, IssuableTokenTypes: []string{identitybroker.TokenTypeIDJAG}, ExpiresAt: expires}},
	}, nil
}

// refuseWith makes every later exchange fail with AS-1's refusal carrying
// reason; an empty reason accepts again.
func (a *fakeAS1) refuseWith(reason string) {
	a.setRefusal(nil)
	if reason != "" {
		a.setRefusal(identitybroker.NewServerRefusal(http.StatusBadRequest, "invalid_request", reason))
	}
}

func (a *fakeAS1) setRefusal(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = err
}

// closeDuringExchange makes each later exchange close the broker session of
// the host session the latest open named, as a CloseSession landing while
// AS-1 converts the token.
func (f *sessionOpenFixture) closeDuringExchange(t *testing.T) {
	f.as1.mu.Lock()
	defer f.as1.mu.Unlock()
	f.as1.during = func() {
		opens := f.broker.openRequests()
		host := session.SessionID(opens[len(opens)-1].HostSessionID)
		open, ok, err := f.broker.inner.FindSession(context.Background(), identitybroker.FindSessionRequest{RootHostSessionID: string(host)})
		if err != nil || !ok {
			t.Errorf("no broker session to close during the exchange (%v)", err)
			return
		}
		if err := f.broker.inner.CloseSession(context.Background(), identitybroker.CloseSessionRequest{SessionID: open.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
			t.Error(err)
		}
	}
}

func (a *fakeAS1) exchanges() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// accessTokenFor is an AS-1-shaped access token for owner, distinct per jti.
// The broker reads its sub_id, jti, and exp without verifying it; the test
// validator vouches for it.
func accessTokenFor(owner *session.Principal, jti string) string {
	enc := base64.RawURLEncoding
	claims, err := json.Marshal(map[string]any{
		"jti":    jti,
		"exp":    time.Now().Add(time.Hour).Unix(),
		"sub_id": map[string]string{"format": "iss_sub", "iss": owner.Issuer, "sub": owner.Subject},
	})
	if err != nil {
		panic(err)
	}
	return enc.EncodeToString([]byte(`{"alg":"none","typ":"at+jwt"}`)) + "." + enc.EncodeToString(claims) + ".sig"
}

// sessionOpenFixture is a service whose identity broker converts tokens at a
// fake AS-1, with an authenticator that admits the tokens it mints.
type sessionOpenFixture struct {
	svc    *server.Service
	store  *memstore.Store
	events *memstore.EventLog
	as1    *fakeAS1
	broker *recordingBroker
	// records is the broker's audit sink.
	records *openRecorder
	auth    *server.Authenticator
	tokens  map[string]session.Principal
	next    int
}

func newSessionOpenFixture(t *testing.T, llm *mockllm.Provider, configure ...func(*server.Config)) *sessionOpenFixture {
	t.Helper()
	f := &sessionOpenFixture{as1: &fakeAS1{}, events: memstore.NewEventLog(), tokens: map[string]session.Principal{}, records: &openRecorder{}}
	f.broker = newRecordingBroker(identitybroker.WithAuthServer(f.as1), identitybroker.WithRecorder(f.records))
	f.svc = newIdentityBrokerService(t, f.broker, llm, append([]func(*server.Config){func(cfg *server.Config) {
		f.store = cfg.Store.(*memstore.Store)
		cfg.EventLog = f.events
	}}, configure...)...)
	f.auth = server.NewAuthenticator(server.SecurityConfig{Validator: fakeValidator{ok: f.tokens}})
	return f
}

// openRecorder is an audit sink that keeps nothing and refuses session-open
// records while refuseOpens is set.
type openRecorder struct{ refuseOpens atomic.Bool }

func (r *openRecorder) Record(_ context.Context, rec identitybroker.Record) error {
	if r.refuseOpens.Load() && rec.Header().Type == identitybroker.TypeSessionOpen {
		return errors.New("sink unavailable")
	}
	return nil
}

// token mints a fresh access token for Alice, admitted by f.auth.
func (f *sessionOpenFixture) token() string {
	f.next++
	tok := accessTokenFor(brokerAlice, fmt.Sprintf("jti-%d", f.next))
	f.tokens[tok] = *brokerAlice
	return tok
}

// within runs fn inside a unary request authenticated with a fresh token, and
// returns how many broker opens in it presented a token.
func (f *sessionOpenFixture) within(t *testing.T, fn func(context.Context)) int {
	t.Helper()
	return f.withinBearer(t, f.token(), fn)
}

// withinBearer is within with bearer, such as a token an earlier request
// presented.
func (f *sessionOpenFixture) withinBearer(t *testing.T, bearer string, fn func(context.Context)) int {
	t.Helper()
	before := f.broker.openCount()
	withinRequest(t, "unary", f.auth, bearer, fn)
	presented := 0
	for _, open := range f.broker.openRequests()[before:] {
		if !open.AccessToken.IsZero() {
			presented++
		}
	}
	return presented
}

// save stores sess as Alice's, as a restart or an earlier request left it.
func (f *sessionOpenFixture) save(t *testing.T, sess *session.Session) {
	t.Helper()
	sess.Owner = brokerAlice
	if err := f.store.Save(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
}

// state is everything a request could have changed: every stored session and
// its event log.
func (f *sessionOpenFixture) state(t *testing.T) string {
	t.Helper()
	stored, err := f.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, s := range stored {
		loaded, err := f.store.Load(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := sessnap.Marshal(loaded)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s %s\n", s.ID, snap)
		for ev, err := range f.events.Read(t.Context(), s.ID) {
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "  %s\n", body)
		}
	}
	return out.String()
}

func drain(run *agent.Run) {
	if run == nil {
		return
	}
	for range run.Events() {
	}
}

// TestIdentityBrokerOpenRefusalMapping proves each broker refusal at session
// open reaches the caller as the design's outcome, that a refused open
// changes nothing, and that a broker session the refused open paired is not
// left open.
func TestIdentityBrokerOpenRefusalMapping(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refuse func(*fakeAS1)
		// otherSubID makes the token's sub_id another user than the caller
		// the authenticator verified: a pairing bug the broker refuses.
		otherSubID bool
		// ownedByBob runs a prompt on a session whose broker session belongs
		// to another user, instead of a create.
		ownedByBob bool
		// closeDuring closes the broker session while AS-1 converts the token.
		closeDuring bool
		// unrecorded has the broker's audit sink refuse the open's records.
		unrecorded bool
		want       error
		// as1Called is whether AS-1 sees the token; the broker's own checks
		// refuse without calling it.
		as1Called bool
	}{
		{name: "token_used", refuse: func(a *fakeAS1) { a.refuseWith("token_used") }, want: server.ErrBearerRejected, as1Called: true},
		{name: "subject_invalid", refuse: func(a *fakeAS1) { a.refuseWith("subject_token_invalid") }, want: server.ErrBearerRejected, as1Called: true},
		{name: "invalid_request with no reason", refuse: func(a *fakeAS1) {
			a.setRefusal(identitybroker.NewServerRefusal(http.StatusBadRequest, "invalid_request", ""))
		}, want: server.ErrInternal, as1Called: true},
		{name: "signed_out", refuse: func(a *fakeAS1) { a.refuseWith("signed_out") }, want: server.ErrSignInRequired, as1Called: true},
		{name: "upstream_revoked", refuse: func(a *fakeAS1) { a.refuseWith("upstream_revoked") }, want: server.ErrSignInRequired, as1Called: true},
		{name: "owner_action_required", refuse: func(a *fakeAS1) { a.refuseWith("owner_action_required") }, want: server.ErrSignInRequired, as1Called: true},
		{name: "owner_mismatch", refuse: func(*fakeAS1) {}, otherSubID: true, want: server.ErrIdentityBrokerSessionRefused},
		{name: "session_owned", refuse: func(*fakeAS1) {}, ownedByBob: true, want: server.ErrIdentityBrokerSessionRefused},
		{name: "unavailable", refuse: func(a *fakeAS1) {
			a.setRefusal(identitybroker.NewServerRefusal(http.StatusServiceUnavailable, "temporarily_unavailable", ""))
		}, want: server.ErrIdentityBrokerUnavailable, as1Called: true},
		{name: "invalid_client", refuse: func(a *fakeAS1) {
			a.setRefusal(identitybroker.NewServerRefusal(http.StatusUnauthorized, "invalid_client", ""))
		}, want: server.ErrInternal, as1Called: true},
		// A request whose broker session closed while its token was
		// converted, and whose session is still stored, fails as retryable;
		// after a 503 the client refreshes the token it presented.
		{name: "session_closed during exchange", refuse: func(*fakeAS1) {}, closeDuring: true, want: server.ErrIdentityBrokerUnavailable, as1Called: true},
		// An open that converted the token but whose record the broker's
		// audit sink did not accept is undone; the token is spent, so it
		// fails as for a refused token (record_not_accepted).
		{name: "record_not_accepted after the conversion", refuse: func(*fakeAS1) {}, unrecorded: true, want: server.ErrBearerRejected, as1Called: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			llm := mockllm.New(mockllm.TextTurn("must not run"))
			f := newSessionOpenFixture(t, llm)
			var run func(context.Context) error
			// A broker session can close during the exchange only if it
			// exists already: a new one is not reachable until its open is
			// recorded. So the close runs on a prompt whose root's broker
			// session holds no refresh token.
			if tc.ownedByBob || tc.closeDuring {
				sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
				if err != nil {
					t.Fatal(err)
				}
				alices := wantBrokerSession(t, f.broker, sess)
				if err := f.broker.inner.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: alices.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
					t.Fatal(err)
				}
				owner := identitybroker.Owner{Issuer: brokerAlice.Issuer, Subject: brokerAlice.Subject}
				if tc.ownedByBob {
					owner.Subject = "bob-117"
				}
				if _, err := f.broker.inner.OpenSession(t.Context(), identitybroker.OpenSessionRequest{
					HostSessionID: string(sess.ID), Incarnation: string(sess.Incarnation()), Owner: owner,
				}); err != nil {
					t.Fatal(err)
				}
				run = func(ctx context.Context) error { return runToEnd(ctx, t, f.svc, sess.ID) }
			} else {
				run = func(ctx context.Context) error {
					_, err := f.svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
					return err
				}
			}
			tc.refuse(f.as1)
			if tc.closeDuring {
				f.closeDuringExchange(t)
			}
			f.records.refuseOpens.Store(tc.unrecorded)
			bearer := f.token()
			if tc.otherSubID {
				bearer = accessTokenFor(&session.Principal{Issuer: brokerAlice.Issuer, Subject: "bob-117"}, "jti-mismatch")
				f.tokens[bearer] = *brokerAlice
			}
			before, opensBefore := f.state(t), f.broker.openCount()
			var err error
			withinRequest(t, "unary", f.auth, bearer, func(ctx context.Context) { err = run(ctx) })
			if !errors.Is(err, tc.want) {
				t.Fatalf("open = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), bearer) {
				t.Fatal("the error contains the access token")
			}
			if got := f.as1.exchanges() > 0; got != tc.as1Called {
				t.Fatalf("AS-1 called %t, want %t", got, tc.as1Called)
			}
			if after := f.state(t); after != before {
				t.Fatalf("a refused open changed state:\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if llm.Calls() != 0 {
				t.Fatal("the agent ran after a refused open")
			}
			if !tc.ownedByBob {
				// A refused open leaves no broker session open: neither the
				// one a refused create would have created nor one closed
				// during the exchange.
				host := session.SessionID(f.broker.openRequests()[opensBefore].HostSessionID)
				if open, ok := f.broker.find(t, host); ok {
					t.Fatalf("the refused open left broker session %+v open", open)
				}
			}
		})
	}
}

// TestIdentityBrokerDeleteClosesAnOpenInProgress proves that deleting a
// session while another replica's open of its broker session is still in
// progress, longer than the delete's broker timeout, leaves no broker session
// open: the delete closes the host session without waiting, and the open,
// once it ends, fails and stores no refresh token.
func TestIdentityBrokerDeleteClosesAnOpenInProgress(t *testing.T) {
	restore := server.SetEngineCloseTimeoutForTest(50 * time.Millisecond)
	defer restore()
	f := newSessionOpenFixture(t, mockllm.New())
	sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	alices := wantBrokerSession(t, f.broker, sess)
	if err := f.broker.inner.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: alices.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	f.as1.mu.Lock()
	f.as1.during = func() {
		close(entered)
		<-release
	}
	f.as1.mu.Unlock()
	opened := make(chan error, 1)
	go func() {
		// Another replica opens the host session again, creating a new
		// broker session; its exchange stalls past the delete's timeout.
		_, err := f.broker.inner.OpenSession(context.Background(), identitybroker.OpenSessionRequest{
			HostSessionID: string(sess.ID), Incarnation: string(sess.Incarnation()),
			Owner:       identitybroker.Owner{Issuer: brokerAlice.Issuer, Subject: brokerAlice.Subject},
			AccessToken: identitybroker.NewToken(f.token()),
		})
		opened <- err
	}()
	<-entered
	if err := f.svc.DeleteSession(aliceContext(t), sess.ID); err != nil {
		t.Fatalf("DeleteSession during an open: %v", err)
	}
	close(release)
	err = <-opened
	var brokerErr *identitybroker.Error
	if !errors.As(err, &brokerErr) || brokerErr.Reason != identitybroker.ReasonSessionClosed {
		t.Fatalf("the open in progress at the delete = %v, want it refused as session_closed", err)
	}
	if open, ok := f.broker.find(t, sess.ID); ok {
		t.Fatalf("the delete left broker session %+v open", open)
	}
}

// TestIdentityBrokerRepeatedUnrecordedOpenIsUnavailable proves that a
// converted open whose record the broker's audit sink did not accept fails as
// for a refused token the first time, and as the broker being unavailable
// when the same caller's previous such open, of any host session, failed the
// same way within a minute, so a sink outage does not have the client spend
// fresh tokens (credentials-and-lifecycle.md step (3)). Creates open a new
// host session each time, so the rule keys on the caller alone; presenting
// the token a 503 spent again (token_used) keeps the rule, and a success ends
// it.
func TestIdentityBrokerRepeatedUnrecordedOpenIsUnavailable(t *testing.T) {
	f := newSessionOpenFixture(t, mockllm.New(mockllm.TextTurn("must not run")))
	sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	// The session's broker session holds no refresh token, so a prompt
	// presents its token.
	alices := wantBrokerSession(t, f.broker, sess)
	if err := f.broker.inner.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: alices.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
		t.Fatal(err)
	}
	prompt := func(bearer string) error {
		var err error
		withinRequest(t, "unary", f.auth, bearer, func(ctx context.Context) { err = runToEnd(ctx, t, f.svc, sess.ID) })
		return err
	}
	create := func(bearer string) error {
		var err error
		withinRequest(t, "unary", f.auth, bearer, func(ctx context.Context) {
			_, err = f.svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
		})
		return err
	}
	f.records.refuseOpens.Store(true)
	if err := prompt(f.token()); !errors.Is(err, server.ErrBearerRejected) {
		t.Fatalf("first unrecorded open = %v, want %v", err, server.ErrBearerRejected)
	}
	// Each create opens a new host session, and repeats the refusal.
	spent := f.token()
	if err := create(spent); !errors.Is(err, server.ErrIdentityBrokerUnavailable) {
		t.Fatalf("repeated unrecorded open by a create = %v, want %v", err, server.ErrIdentityBrokerUnavailable)
	}
	// The 503 spent the token: presenting it again is token_used, which
	// does not end the rule.
	if err := create(spent); !errors.Is(err, server.ErrBearerRejected) {
		t.Fatalf("create with the token the 503 spent = %v, want %v", err, server.ErrBearerRejected)
	}
	if err := create(f.token()); !errors.Is(err, server.ErrIdentityBrokerUnavailable) {
		t.Fatalf("unrecorded open after token_used = %v, want %v", err, server.ErrIdentityBrokerUnavailable)
	}
	// Once the sink accepts the records again, the open succeeds, and the
	// next refusal is a first one.
	f.records.refuseOpens.Store(false)
	if err := create(f.token()); err != nil {
		t.Fatalf("create with the sink back = %v", err)
	}
	f.records.refuseOpens.Store(true)
	if err := create(f.token()); !errors.Is(err, server.ErrBearerRejected) {
		t.Fatalf("unrecorded open after a success = %v, want %v", err, server.ErrBearerRejected)
	}
}

// TestIdentityBrokerOpenOfAClosedHostSession proves how an open the broker
// refuses with session_closed because its host session was closed is
// answered, with or without the request's token: 404 when the store no
// longer holds the session, and the retryable 503 when it does, as after a
// scheduled run ends, which keeps the session for result delivery. A token
// is never answered bearer_rejected here, as the refusal converted nothing.
func TestIdentityBrokerOpenOfAClosedHostSession(t *testing.T) {
	closeHost := func(t *testing.T, f *sessionOpenFixture, sess *session.Session) {
		t.Helper()
		req := identitybroker.CloseSessionRequest{RootHostSessionID: string(sess.ID), RootHostIncarnation: string(sess.Incarnation()), Reason: identitybroker.ReasonSessionClosed}
		if err := f.broker.inner.CloseSession(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	interactive := func(t *testing.T, f *sessionOpenFixture) *session.Session {
		t.Helper()
		sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		wantBrokerSession(t, f.broker, sess)
		return sess
	}

	t.Run("deleted while the request opened it", func(t *testing.T) {
		f := newSessionOpenFixture(t, mockllm.New(mockllm.TextTurn("must not run")))
		sess := interactive(t, f)
		// The delete lands after the request loaded the session, before its
		// open reaches the broker.
		f.broker.set(func(b *recordingBroker) {
			b.beforeOpen = func(identitybroker.OpenSessionRequest) {
				if err := f.store.Delete(context.Background(), sess.ID); err != nil {
					t.Error(err)
				}
				closeHost(t, f, sess)
			}
		})
		closeHost(t, f, sess)
		err := runToEnd(aliceContext(t), t, f.svc, sess.ID)
		if !errors.Is(err, server.ErrNotFound) {
			t.Fatalf("open of a deleted session = %v, want %v", err, server.ErrNotFound)
		}
	})

	t.Run("a scheduled run ended and the session is kept", func(t *testing.T) {
		f := newSessionOpenFixture(t, mockllm.New(mockllm.TextTurn("must not run")))
		sess, err := f.svc.CreateSessionWithProfile(t.Context(), session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault,
			server.WithSessionID("fire-3"), server.WithOwner(brokerAlice), server.WithScheduledRelationship("nightly", ""))
		if err != nil {
			t.Fatal(err)
		}
		wantBrokerSession(t, f.broker, sess)
		f.svc.EndScheduledRun(t.Context(), sess)
		// A later run of the kept session opens it again.
		before := f.broker.openCount()
		run, err := f.svc.StartScheduledRunContent(t.Context(), sess.ID, "again", nil)
		if run != nil {
			drain(run)
		}
		if f.broker.openCount() != before+1 {
			t.Fatalf("opens after the scheduled run ended = %d, want 1", f.broker.openCount()-before)
		}
		if !errors.Is(err, server.ErrIdentityBrokerUnavailable) {
			t.Fatalf("open of a kept session whose scheduled run ended = %v, want %v", err, server.ErrIdentityBrokerUnavailable)
		}
	})

	t.Run("an open presenting a token", func(t *testing.T) {
		f := newSessionOpenFixture(t, mockllm.New(mockllm.TextTurn("must not run")))
		sess := interactive(t, f)
		closeHost(t, f, sess)
		var err error
		if n := f.within(t, func(ctx context.Context) { err = runToEnd(ctx, t, f.svc, sess.ID) }); n != 1 {
			t.Fatalf("opens presenting the request's token = %d, want 1", n)
		}
		if !errors.Is(err, server.ErrIdentityBrokerUnavailable) || errors.Is(err, server.ErrBearerRejected) {
			t.Fatalf("open presenting a token for a closed host session = %v, want %v without the bearer_rejected tag", err, server.ErrIdentityBrokerUnavailable)
		}
	})
}

// TestIdentityBrokerRefusedTokenChangesNothing proves that on every path that
// opens a broker session with the request's token, a refused token is
// answered with the tagged 401 before the request changed anything: no
// session, history, event, or cancelled run, though each path saves after its
// open. Each path then runs with an accepted token, and no request presents
// its token twice.
func TestIdentityBrokerRefusedTokenChangesNothing(t *testing.T) {
	type pathFixture struct {
		f   *sessionOpenFixture
		run func(context.Context) error
		// extra reports changes outside the store and event log.
		extra func() string
	}
	// settledRun runs a prompt to its end and retires the run, as a client's
	// finished request leaves the session.
	settledRun := func(t *testing.T, f *sessionOpenFixture, id session.SessionID) {
		t.Helper()
		ctx := aliceContext(t)
		run, err := f.svc.StartRun(ctx, id, "hello")
		if err != nil {
			t.Fatal(err)
		}
		drain(run)
		f.svc.Persist(ctx, id)
		f.svc.FinishRun(id, run)
	}
	// failedSession is a session whose run failed retryably, so a prompt would
	// recover it and a retry would rerun the step, both saving.
	failedSession := func(t *testing.T, f *sessionOpenFixture) session.SessionID {
		t.Helper()
		sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		settledRun(t, f, sess.ID)
		if loaded, err := f.store.Load(t.Context(), sess.ID); err != nil || loaded.State != session.StateFailed {
			t.Fatalf("setup: session %v, %v; want it failed", loaded, err)
		}
		return sess.ID
	}
	retryable := mockllm.ErrorTurn(&retryFailure{session.RetryDispositionRetryable, session.StreamProgressPrecommit})
	paths := map[string]func(t *testing.T) pathFixture{
		"create": func(t *testing.T) pathFixture {
			f := newSessionOpenFixture(t, mockllm.New())
			return pathFixture{f: f, run: func(ctx context.Context) error {
				_, err := f.svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
				return err
			}}
		},
		"fork": func(t *testing.T) pathFixture {
			f := newSessionOpenFixture(t, mockllm.New())
			source, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			return pathFixture{f: f, run: func(ctx context.Context) error {
				_, err := f.svc.ForkSessionSuccessor(ctx, server.ForkSuccessorRequest{Source: source.ID})
				return err
			}}
		},
		"clear": func(t *testing.T) pathFixture {
			var mu sync.Mutex
			var cleared []session.SessionID
			f := newSessionOpenFixture(t, mockllm.New(), func(cfg *server.Config) {
				cfg.SessionCleared = func(id session.SessionID) {
					mu.Lock()
					cleared = append(cleared, id)
					mu.Unlock()
				}
			})
			source, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			return pathFixture{f: f, run: func(ctx context.Context) error {
				_, err := f.svc.ClearSessionSuccessor(ctx, source.ID, server.SuccessorPlacement{})
				return err
			}, extra: func() string {
				mu.Lock()
				defer mu.Unlock()
				return fmt.Sprint(cleared)
			}}
		},
		"prompt": func(t *testing.T) pathFixture {
			// The first run fails, so the next run entry would recover the
			// session and save it: the refusal must come before that.
			llm := mockllm.New(retryable, mockllm.TextTurn("done"))
			f := newSessionOpenFixture(t, llm)
			id := failedSession(t, f)
			return pathFixture{f: f, run: func(ctx context.Context) error {
				return runToEnd(ctx, t, f.svc, id)
			}, extra: func() string { return fmt.Sprint(llm.Calls()) }}
		},
		"retry": func(t *testing.T) pathFixture {
			// Retrying the failed run saves the retry and runs the step again.
			llm := mockllm.New(retryable, mockllm.TextTurn("done"))
			f := newSessionOpenFixture(t, llm)
			id := failedSession(t, f)
			return pathFixture{f: f, run: func(ctx context.Context) error {
				run, err := f.svc.RetryFailedRun(ctx, id)
				drain(run)
				return err
			}, extra: func() string { return fmt.Sprint(llm.Calls()) }}
		},
		"approval": func(t *testing.T) pathFixture {
			// A persisted ask: resuming it records the verdict and saves.
			llm := mockllm.New(mockllm.TextTurn("done"))
			f := newSessionOpenFixture(t, llm)
			parked, ask := makePersistedControlSession(t, "approval-session")
			f.save(t, parked)
			return pathFixture{f: f, run: func(ctx context.Context) error {
				run, err := f.svc.ApproveRun(ctx, parked.ID, ask.AskID, session.VerdictAllowOnce, parked.RunID())
				drain(run)
				return err
			}, extra: func() string { return fmt.Sprint(llm.Calls()) }}
		},
		"run ask": func(t *testing.T) pathFixture {
			llm := mockllm.New(mockllm.TextTurn("done"))
			f := newSessionOpenFixture(t, llm)
			parked, ask := makePersistedControlSession(t, "run-ask-session")
			f.save(t, parked)
			return pathFixture{f: f, run: func(ctx context.Context) error {
				_, err := f.svc.ResolveRunAsk(ctx, parked.ID, parked.RunID(), ask.AskID, session.VerdictAllowOnce)
				return err
			}, extra: func() string { return fmt.Sprint(llm.Calls()) }}
		},
		"plan ask": func(t *testing.T) pathFixture {
			llm := mockllm.New(mockllm.TextTurn("executed"))
			f := newSessionOpenFixture(t, llm)
			parked := makePlanControlSession(t, "plan-ask-session")
			f.save(t, parked)
			return pathFixture{f: f, run: func(ctx context.Context) error {
				_, err := f.svc.ResolvePlanAsk(ctx, parked.ID, parked.RunID(), "plan-ask", session.VerdictAllowOnce)
				return err
			}, extra: func() string { return fmt.Sprint(llm.Calls()) }}
		},
		"compact": func(t *testing.T) pathFixture {
			// Compaction rewrites the history it summarises and saves it.
			llm := mockllm.New(mockllm.TextTurn("one"), mockllm.TextTurn("two"), mockllm.TextTurn("summary"))
			f := newSessionOpenFixture(t, llm)
			sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				settledRun(t, f, sess.ID)
			}
			return pathFixture{f: f, run: func(ctx context.Context) error {
				_, err := f.svc.CompactSession(ctx, sess.ID, brokerAlice)
				return err
			}, extra: func() string { return fmt.Sprint(llm.Calls()) }}
		},
		"team": func(t *testing.T) pathFixture {
			ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
			env := tool.MustEnvironment(ref, memfs.NewWorkspace("/ws"), memledger.New(), nil)
			provider := &teamRootCaptureProvider{}
			f := newSessionOpenFixture(t, mockllm.New(), func(cfg *server.Config) {
				cfg.PlacementProvider = delegationPlacementProvider{binding: server.PlacementBinding{Environment: env, Ref: ref}}
				cfg.PlacementScope = "test-scope"
				cfg.MemberEngine = func(*team.Team, agent.MemberSpec, string) agent.MemberBuild {
					return agent.MemberBuild{Engine: agent.NewEngine(agent.Deps{LLM: provider, Catalog: tool.NewCatalog(), Model: "test"})}
				}
			})
			root := session.New("team-root", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
			if err := root.RestoreLabels(brokerAlice, session.Authority{}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.Create(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			teamID, _, err := f.svc.CreateTeamForSession(t.Context(), root.ID, "reviewers", "goal", 0, []agent.MemberSpec{{Name: "lead", Lead: true}})
			if err != nil {
				t.Fatal(err)
			}
			return pathFixture{f: f, run: func(ctx context.Context) error {
				_, err := f.svc.RunTeam(ctx, teamID, func(agent.TeamEvent) {})
				return err
			}, extra: func() string {
				provider.mu.Lock()
				defer provider.mu.Unlock()
				return fmt.Sprint(len(provider.pairs))
			}}
		},
	}
	for name, setup := range paths {
		t.Run(name, func(t *testing.T) {
			p := setup(t)
			before, extraBefore := p.f.state(t), ""
			if p.extra != nil {
				extraBefore = p.extra()
			}
			p.f.as1.refuseWith("token_used")
			var err error
			if n := p.f.within(t, func(ctx context.Context) { err = p.run(ctx) }); n != 1 {
				t.Fatalf("the refused request presented its token %d times, want once (it returned %v)", n, err)
			}
			if !errors.Is(err, server.ErrBearerRejected) {
				t.Fatalf("with a refused token: %v, want ErrBearerRejected", err)
			}
			if after := p.f.state(t); after != before {
				t.Fatalf("a refused token changed state:\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if p.extra != nil {
				if got := p.extra(); got != extraBefore {
					t.Fatalf("a refused token changed %s to %s", extraBefore, got)
				}
			}
			// Control: the same request with an accepted token, presenting it
			// at most once however many opens the path makes.
			p.f.as1.refuseWith("")
			if n := p.f.within(t, func(ctx context.Context) { err = p.run(ctx) }); n > 1 {
				t.Fatalf("the accepted request presented its token %d times, want at most once", n)
			}
			if err != nil {
				t.Fatalf("with an accepted token: %v", err)
			}
		})
	}
}

// TestIdentityBrokerClearKeepsARunningSourceOnARefusedToken proves a clear
// whose token is refused neither cancels the source's run in flight nor
// changes its history.
func TestIdentityBrokerClearKeepsARunningSourceOnARefusedToken(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(port.LLMRequest) {
		once.Do(func() { close(entered) })
		<-release
	})}, mockllm.TextTurn("done"))
	f := newSessionOpenFixture(t, llm)
	// Released on every exit, so a failure before the release cannot leave the
	// model call blocked.
	var releaseOnce sync.Once
	releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRun)
	ctx := aliceContext(t)
	source, err := f.svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.svc.StartRun(ctx, source.ID, "hello")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the source's run never reached the model")
	}
	before := f.state(t)
	f.as1.refuseWith("token_used")
	f.within(t, func(ctx context.Context) {
		_, err = f.svc.ClearSessionSuccessor(ctx, source.ID, server.SuccessorPlacement{})
	})
	if !errors.Is(err, server.ErrBearerRejected) {
		t.Fatalf("clear with a refused token: %v, want ErrBearerRejected", err)
	}
	if after := f.state(t); after != before {
		t.Fatalf("the refused clear changed state:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	releaseRun()
	var evs []session.Event
	for ev := range run.Events() {
		evs = append(evs, ev)
	}
	f.svc.FinishRun(source.ID, run)
	if hasResultWithStop(evs, session.StopCancelled) || !hasResultWithStop(evs, session.StopEndTurn) {
		t.Fatalf("the source's run after the refused clear stopped with %v, want it to finish its turn", stopReasonsOf(evs))
	}
	if loaded, err := f.store.Load(t.Context(), source.ID); err != nil || loaded.State != session.StateCompleted {
		t.Fatalf("source after its run: %v, %v; want it completed", loaded, err)
	}
}

// TestIdentityBrokerClearClosesItsBrokerSessionWhenTheSuccessorIsNotSaved
// proves the broker session Clear opens before cancelling the source is
// closed when no successor is saved, here because the source vanished.
func TestIdentityBrokerClearClosesItsBrokerSessionWhenTheSuccessorIsNotSaved(t *testing.T) {
	f := newSessionOpenFixture(t, mockllm.New())
	source, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var successorHost session.SessionID
	f.broker.set(func(b *recordingBroker) {
		b.afterOpen = func(req identitybroker.OpenSessionRequest) {
			if req.HostSessionID != string(source.ID) && successorHost == "" {
				successorHost = session.SessionID(req.HostSessionID)
				// The source goes away between the successor's broker open and
				// its creation, as a concurrent delete would leave it.
				if err := f.store.Delete(context.Background(), source.ID); err != nil {
					t.Error(err)
				}
			}
		}
	})
	closes := f.broker.closeCount()
	var successor session.SessionID
	f.within(t, func(ctx context.Context) {
		successor, err = f.svc.ClearSessionSuccessor(ctx, source.ID, server.SuccessorPlacement{})
	})
	if successor != "" {
		t.Fatalf("clear of a vanished source = %q, %v; want no successor", successor, err)
	}
	if successorHost == "" {
		t.Fatal("clear opened no broker session for its successor")
	}
	if open, ok := f.broker.find(t, successorHost); ok {
		t.Fatalf("the unsaved successor's broker session %+v is still open", open)
	}
	if f.broker.closeCount() == closes {
		t.Fatal("clear closed no broker session")
	}
}

// TestIdentityBrokerLostCreateRaceClosesOnlyTheLosersBrokerSession runs two
// replicas, each with its own in-process broker, creating the same session ID
// against one store. Both find no broker session and open one before saving;
// the loser's save fails, so it closes its own broker session by ID while the
// winner's stays open.
func TestIdentityBrokerLostCreateRaceClosesOnlyTheLosersBrokerSession(t *testing.T) {
	winner := newSessionOpenFixture(t, mockllm.New())
	loser := newSessionOpenFixture(t, mockllm.New(), func(cfg *server.Config) { cfg.Store = winner.store })
	loser.store = winner.store
	create := func(f *sessionOpenFixture) (*session.Session, error) {
		var sess *session.Session
		var err error
		f.within(t, func(ctx context.Context) {
			sess, err = f.svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("dup"))
		})
		return sess, err
	}
	// The winner's whole create runs while the loser is between its broker
	// open and its save: both found no session and no broker session.
	var won *session.Session
	var wonErr error
	var once sync.Once
	loser.broker.set(func(b *recordingBroker) {
		b.afterOpen = func(identitybroker.OpenSessionRequest) {
			once.Do(func() { won, wonErr = create(winner) })
		}
	})
	lost, lostErr := create(loser)
	if wonErr != nil || won == nil {
		t.Fatalf("the winning create = %v, %v", won, wonErr)
	}
	winning, ok := winner.broker.find(t, "dup")
	if !ok || !winning.HoldsRefreshToken {
		t.Fatalf("winner's broker session = %+v (%v), want one holding a refresh token", winning, ok)
	}
	// The store's refusal of the duplicate reaches the client as an invalid
	// argument naming the existing ID.
	if !errors.Is(lostErr, server.ErrInvalidArgument) || !strings.Contains(lostErr.Error(), "already exists") || lost != nil {
		t.Fatalf("the losing create = %v, %v; want ErrInvalidArgument for an existing session ID", lost, lostErr)
	}
	if stored, err := winner.store.Load(t.Context(), "dup"); err != nil || stored.Incarnation() != won.Incarnation() {
		t.Fatalf("stored dup = %v, %v; want the winner's", stored, err)
	}
	if open, ok := loser.broker.find(t, "dup"); ok {
		t.Fatalf("the loser's broker session %+v outlived its failed save", open)
	}
	if loser.as1.exchanges() != 1 || loser.broker.openCount() != 1 {
		t.Fatalf("loser: %d exchanges, %d opens; want its one pre-open", loser.as1.exchanges(), loser.broker.openCount())
	}
	if loser.broker.closeCount() != 1 {
		t.Fatalf("loser closed %d broker sessions, want its own one", loser.broker.closeCount())
	}
	if got, ok := winner.broker.find(t, "dup"); !ok || got.ID != winning.ID {
		t.Fatalf("winner's broker session after the race = %+v (%v), want %s", got, ok, winning.ID)
	}
}

// TestIdentityBrokerSendsATokenOnlyWithoutALiveRefreshToken proves a session
// whose broker session holds a refresh token does not spend later requests'
// tokens.
func TestIdentityBrokerSendsATokenOnlyWithoutALiveRefreshToken(t *testing.T) {
	f := newSessionOpenFixture(t, mockllm.New(mockllm.TextTurn("one"), mockllm.TextTurn("two")))
	var sess *session.Session
	var err error
	f.within(t, func(ctx context.Context) { sess, err = f.svc.CreateSession(ctx, session.ModeDefault, session.Limits{}) })
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := f.broker.find(t, sess.ID); !ok || !got.HoldsRefreshToken || f.as1.exchanges() != 1 {
		t.Fatalf("after create: broker session %+v (%v), %d exchanges; want one holding a refresh token", got, ok, f.as1.exchanges())
	}
	for range 2 {
		if n := f.within(t, func(ctx context.Context) { err = runToEnd(ctx, t, f.svc, sess.ID) }); n != 0 {
			t.Fatalf("a run presented its token %d times to a session holding a refresh token", n)
		}
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	}
	if n := f.as1.exchanges(); n != 1 {
		t.Fatalf("exchanges after two runs = %d, want the create's one", n)
	}
}

// TestIdentityBrokerConvertsATokenForASessionHoldingNone proves a session
// paired without a token, such as one created without a user request, takes
// the next request's token.
func TestIdentityBrokerConvertsATokenForASessionHoldingNone(t *testing.T) {
	f := newSessionOpenFixture(t, mockllm.New(mockllm.TextTurn("done")))
	sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := f.broker.find(t, sess.ID); !ok || got.HoldsRefreshToken {
		t.Fatalf("after a create without a token: broker session %+v (%v), want one holding no refresh token", got, ok)
	}
	if n := f.within(t, func(ctx context.Context) { err = runToEnd(ctx, t, f.svc, sess.ID) }); n != 1 {
		t.Fatalf("the run presented its token %d times, want once", n)
	}
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, ok := f.broker.find(t, sess.ID); !ok || !got.HoldsRefreshToken || f.as1.exchanges() != 1 {
		t.Fatalf("after a run with a token: broker session %+v (%v), %d exchanges; want it holding the run's", got, ok, f.as1.exchanges())
	}
}

// TestIdentityBrokerCloseDuringConversionIsRetryable proves a run whose
// broker session closes while its token is converted, while the session is
// still stored, fails as retryable, not bearer_rejected, having changed
// nothing.
func TestIdentityBrokerCloseDuringConversionIsRetryable(t *testing.T) {
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	f := newSessionOpenFixture(t, llm)
	sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	f.closeDuringExchange(t)
	before := f.state(t)
	f.within(t, func(ctx context.Context) { err = runToEnd(ctx, t, f.svc, sess.ID) })
	if !errors.Is(err, server.ErrIdentityBrokerUnavailable) || errors.Is(err, server.ErrBearerRejected) {
		t.Fatalf("run whose broker session closed during the conversion: %v, want ErrIdentityBrokerUnavailable", err)
	}
	if n := f.as1.exchanges(); n != 1 {
		t.Fatalf("exchanges = %d, want 1", n)
	}
	if after := f.state(t); after != before {
		t.Fatalf("the refused run changed state:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if llm.Calls() != 0 {
		t.Fatal("the agent ran")
	}
}

// TestIdentityBrokerReopenNeverRepresentsAConvertedToken proves that when the
// broker session closes between an open that converted the request's token
// and the agent's registration, the request opens no new broker session with
// the spent token and is answered as an open refused with session_closed
// (credentials-and-lifecycle.md step (3)): 503 while the session remains, so
// the client refreshes its token before retrying, and 404 once it is gone,
// including when it was created again under its ID. Neither is the
// bearer_rejected 401.
func TestIdentityBrokerReopenNeverRepresentsAConvertedToken(t *testing.T) {
	for _, tt := range []struct {
		name    string
		closeAs closeKind
		want    error
	}{
		{name: "the session remains", closeAs: closeKept, want: server.ErrIdentityBrokerUnavailable},
		{name: "the session was deleted", closeAs: closeDeleted, want: server.ErrNotFound},
		{name: "the session was created again under its ID", closeAs: closeRecreated, want: server.ErrNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, sess := newCloseAfterConvertFixture(t, tt.closeAs)
			before, opensBefore := f.state(t), f.broker.openCount()
			var err error
			if n := f.within(t, func(ctx context.Context) { err = runToEnd(ctx, t, f.svc, sess.ID) }); n != 1 {
				t.Fatalf("the run presented its token %d times, want once", n)
			}
			if !errors.Is(err, tt.want) || errors.Is(err, server.ErrBearerRejected) {
				t.Fatalf("run whose broker session closed after converting its token: %v, want %v without the bearer_rejected tag", err, tt.want)
			}
			f.wantRefusedBeforeTheAgent(t)
			if n := f.broker.openCount() - opensBefore; n != 1 {
				t.Fatalf("opens = %d, want 1: no second open in the same request", n)
			}
			if after := f.state(t); tt.closeAs == closeKept && after != before {
				t.Fatalf("the refused run changed state:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// closeAfterConvertFixture is a session open fixture whose saved session's
// broker session closes, once, as the next run registers its agent.
type closeAfterConvertFixture struct {
	*sessionOpenFixture
	llm *mockllm.Provider
	// exchangesBefore is the token exchanges at AS-1 before the run.
	exchangesBefore int
}

// closeKind is how newCloseAfterConvertFixture closes the broker session.
type closeKind int

const (
	// closeKept closes the broker session; the session remains.
	closeKept closeKind = iota
	// closeDeleted deletes the session and closes its host session's
	// incarnation, as a delete does.
	closeDeleted
	// closeRecreated is closeDeleted, then saves a new session under its ID.
	closeRecreated
)

// newCloseAfterConvertFixture saves a session of Alice's whose agent did not
// register at create, then arranges for its broker session to close, as
// closeAs says, as the next run's open registers the agent.
func newCloseAfterConvertFixture(t *testing.T, closeAs closeKind) (*closeAfterConvertFixture, *session.Session) {
	t.Helper()
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	f := &closeAfterConvertFixture{sessionOpenFixture: newSessionOpenFixture(t, llm), llm: llm}
	f.broker.set(func(b *recordingBroker) { b.registerUnavailable = true })
	sess, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	f.broker.set(func(b *recordingBroker) {
		b.registerUnavailable = false
		b.beforeRegister = func(req identitybroker.RegisterAgentRequest) {
			once.Do(func() {
				if closeAs == closeKept {
					_ = b.inner.CloseSession(context.Background(), identitybroker.CloseSessionRequest{SessionID: req.SessionID, Reason: identitybroker.ReasonSessionClosed})
					return
				}
				if err := f.store.Delete(context.Background(), sess.ID); err != nil {
					t.Error(err)
				}
				_ = b.inner.CloseSession(context.Background(), identitybroker.CloseSessionRequest{
					RootHostSessionID: string(sess.ID), RootHostIncarnation: string(sess.Incarnation()), Reason: identitybroker.ReasonSessionClosed,
				})
				if closeAs == closeRecreated {
					again := session.New(sess.ID, session.ModeDefault, sess.EnvironmentRef, session.Limits{}, time.Now())
					if again.Incarnation() == sess.Incarnation() {
						t.Error("the session created again kept the deleted incarnation")
					}
					f.save(t, again)
				}
			})
		}
	})
	f.exchangesBefore = f.as1.exchanges()
	return f, sess
}

// wantRefusedBeforeTheAgent fails unless the request converted its token
// once, presented it to no second open, and never ran the agent.
func (f *closeAfterConvertFixture) wantRefusedBeforeTheAgent(t *testing.T) {
	t.Helper()
	if n := f.as1.exchanges() - f.exchangesBefore; n != 1 {
		t.Fatalf("token exchanges = %d, want 1", n)
	}
	presented := 0
	for _, open := range f.broker.openRequests() {
		if !open.AccessToken.IsZero() {
			presented++
		}
	}
	if presented != 1 {
		t.Fatalf("opens presenting a token = %d, want 1: the spent token was presented again", presented)
	}
	if f.llm.Calls() != 0 {
		t.Fatal("the agent ran")
	}
}

// TestIdentityBrokerRefusalAfterAResponseIsNotTagged proves a reason the
// server tags bearer_rejected (token_used, session_closed) on an open made
// after the stream answered is never
// reported with the bearer_rejected tag: the client could not replay it.
func TestIdentityBrokerRefusalAfterAResponseIsNotTagged(t *testing.T) {
	// session_closed tags no open of a saved session: the session is still
	// stored, so it is retryable; token_used tags an open that converted the
	// token, and a late open presented none.
	for reason, want := range map[identitybroker.Reason]error{
		identitybroker.ReasonTokenUsed:     server.ErrInternal,
		identitybroker.ReasonSessionClosed: server.ErrIdentityBrokerUnavailable,
	} {
		t.Run(string(reason), func(t *testing.T) {
			broker := newRecordingBroker()
			svc := newIdentityBrokerService(t, broker, mockllm.New(mockllm.TextTurn("must not run")))
			auth := server.NewAuthenticator(server.SecurityConfig{Validator: brokerTokenValidator()})
			sess, err := svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			lost := wantBrokerSession(t, broker, sess)
			if err := broker.inner.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: lost.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
				t.Fatal(err)
			}
			broker.set(func(b *recordingBroker) {
				b.openErr = identitybroker.ReasonError(reason, "test broker refuses the open")
			})
			ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("authorization", "Bearer "+userBearer))
			var runErr error
			err = auth.StreamInterceptor()(nil, fakeServerStream{ctx: ctx}, &grpc.StreamServerInfo{FullMethod: "/mecatl.v1.HarnessService/Converse"},
				func(_ any, ss grpc.ServerStream) error {
					if err := ss.SendMsg(&mecatlv1.ConverseResponse{}); err != nil {
						return err
					}
					runErr = runToEnd(ss.Context(), t, svc, sess.ID)
					return nil
				})
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(runErr, want) || errors.Is(runErr, server.ErrBearerRejected) {
				t.Fatalf("open refused with %s after the stream answered: %v; want %v without the bearer_rejected tag", reason, runErr, want)
			}
			// The create's open, then the run's, which came after the answer and so
			// presented nothing.
			if opens := broker.openRequests(); len(opens) != 2 || !opens[1].AccessToken.IsZero() {
				t.Fatalf("opens = %d (late open presented a token: %t), want 2 with the late one presenting none",
					len(opens), len(opens) == 2 && !opens[1].AccessToken.IsZero())
			}
		})
	}
}

// TestIdentityBrokerOpensAfterAResponseCarryNoToken proves a stream or HTTP
// request stops handing its token to the broker once it has answered, since a
// refusal then could not be retried as if nothing happened.
func TestIdentityBrokerOpensAfterAResponseCarryNoToken(t *testing.T) {
	answers := map[string]func(t *testing.T, w http.ResponseWriter){
		"http WriteHeader": func(_ *testing.T, w http.ResponseWriter) { w.WriteHeader(http.StatusOK) },
		"http Write": func(t *testing.T, w http.ResponseWriter) {
			if _, err := w.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		},
		"http Flush": func(t *testing.T, w http.ResponseWriter) {
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Fatal("the response writer lost http.Flusher")
			}
			flusher.Flush()
		},
	}
	for _, surface := range []string{"stream", "http WriteHeader", "http Write", "http Flush"} {
		t.Run(surface, func(t *testing.T) {
			broker := newRecordingBroker()
			svc := newIdentityBrokerService(t, broker, mockllm.New())
			auth := server.NewAuthenticator(server.SecurityConfig{Validator: brokerTokenValidator()})
			create := func(ctx context.Context) {
				if _, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{}); err != nil {
					t.Error(err)
				}
			}
			// Each request opens once, answered first or not: unanswered, the
			// open presents the token (the control); answered, it presents
			// none. No open precedes the answer, so the token is still the
			// request's until the answer drops it.
			for _, answer := range []bool{false, true} {
				before := broker.openCount()
				want := userBearer
				if answer {
					want = ""
				}
				if surface == "stream" {
					ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("authorization", "Bearer "+userBearer))
					err := auth.StreamInterceptor()(nil, fakeServerStream{ctx: ctx}, &grpc.StreamServerInfo{FullMethod: "/mecatl.v1.HarnessService/Converse"},
						func(_ any, ss grpc.ServerStream) error {
							if answer {
								if err := ss.SendMsg(&mecatlv1.ConverseResponse{}); err != nil {
									return err
								}
							}
							create(ss.Context())
							return nil
						})
					if err != nil {
						t.Fatal(err)
					}
					wantNewOpenTokens(t, broker, before, want)
					continue
				}
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions", nil)
				req.Header.Set("Authorization", "Bearer "+userBearer)
				rec := httptest.NewRecorder()
				ran := false
				auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ran = true
					if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok || u.Unwrap() != http.ResponseWriter(rec) {
						t.Error("http.ResponseController cannot reach the underlying writer through Unwrap")
					}
					if answer {
						answers[surface](t, w)
					}
					create(r.Context())
				})).ServeHTTP(rec, req)
				if !ran {
					t.Fatal("handler did not run")
				}
				wantNewOpenTokens(t, broker, before, want)
			}
		})
	}
}

// TestIdentityBrokerRefusalTransportParity proves a refused token reaches the
// client exactly as the authenticator's own rejection does, on both wire
// surfaces, and a revoked authority as sign_in_required.
func TestIdentityBrokerRefusalTransportParity(t *testing.T) {
	codeOf := func(t *testing.T, err error) (codes.Code, string) {
		t.Helper()
		st, ok := status.FromError(err)
		if !ok {
			t.Fatalf("not a status: %v", err)
		}
		return st.Code(), errorCodeOf(t, st)
	}
	restCreate := func(t *testing.T, f *sessionOpenFixture, bearer string) (int, string, string) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions", strings.NewReader(`{}`))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.auth.Middleware(server.NewHTTPHandler(f.svc)).ServeHTTP(rec, req)
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.Code, rec.Header().Get("WWW-Authenticate")
	}
	for _, tc := range []struct{ refusal, wantCode string }{
		{"token_used", "bearer_rejected"},
		{"signed_out", "sign_in_required"},
	} {
		t.Run(tc.refusal, func(t *testing.T) {
			f := newSessionOpenFixture(t, mockllm.New())
			f.as1.refuseWith(tc.refusal)
			client, cleanup := dialGRPCSecure(t, f.svc, f.auth)
			t.Cleanup(cleanup)

			_, err := client.CreateSession(bearerCtx(t.Context(), f.token()), &mecatlv1.CreateSessionRequest{})
			if code, reason := codeOf(t, err); code != codes.Unauthenticated || reason != tc.wantCode {
				t.Fatalf("gRPC create = %v, %q; want Unauthenticated, %q", code, reason, tc.wantCode)
			}
			if tc.wantCode == "bearer_rejected" {
				// The authenticator's own rejection carries the same code and tag.
				_, authErr := client.CreateSession(bearerCtx(t.Context(), "unknown-bearer"), &mecatlv1.CreateSessionRequest{})
				authCode, authReason := codeOf(t, authErr)
				if code, reason := codeOf(t, err); code != authCode || reason != authReason {
					t.Fatalf("broker refusal %v/%q differs from the authenticator's %v/%q", code, reason, authCode, authReason)
				}
			}
			if httpStatus, code, challenge := restCreate(t, f, f.token()); httpStatus != http.StatusUnauthorized || code != tc.wantCode || challenge != `Bearer error="invalid_token"` {
				t.Fatalf("HTTP create = %d %q, challenge %q; want 401 %q with an invalid_token challenge", httpStatus, code, challenge, tc.wantCode)
			}
			if state := f.state(t); state != "" {
				t.Fatalf("refused creates saved:\n%s", state)
			}
		})
	}
	// The authenticator's REST rejection carries the same code as a broker
	// refusal, with the challenge the presented bearer calls for.
	f := newSessionOpenFixture(t, mockllm.New())
	for _, tc := range []struct{ name, bearer, challenge string }{
		{"missing bearer", "", "Bearer"},
		{"invalid bearer", "unknown-bearer", `Bearer error="invalid_token"`},
	} {
		if httpStatus, code, challenge := restCreate(t, f, tc.bearer); httpStatus != http.StatusUnauthorized || code != "bearer_rejected" || challenge != tc.challenge {
			t.Errorf("%s: HTTP create = %d %q, challenge %q; want 401 \"bearer_rejected\", %q", tc.name, httpStatus, code, challenge, tc.challenge)
		}
	}
}

// TestIdentityBrokerFirstOpenTakesAnUnpresentedToken proves the request's
// first broker open takes its token even when it does not present it, because
// the session already holds a refresh token. Here the request carries the
// token an earlier request converted, and the broker session closes after the
// run's repair save: the later open in the request must present nothing, so
// the request does not fail with the tagged 401 after its write.
func TestIdentityBrokerFirstOpenTakesAnUnpresentedToken(t *testing.T) {
	retryable := mockllm.ErrorTurn(&retryFailure{session.RetryDispositionRetryable, session.StreamProgressPrecommit})
	f := newSessionOpenFixture(t, mockllm.New(retryable, mockllm.TextTurn("done")))
	spent := f.token()
	var sess *session.Session
	var err error
	f.withinBearer(t, spent, func(ctx context.Context) { sess, err = f.svc.CreateSession(ctx, session.ModeDefault, session.Limits{}) })
	if err != nil {
		t.Fatal(err)
	}
	// The run fails retryably, so the next run entry recovers the session and
	// saves it before its engine opens the broker session again.
	ctx := aliceContext(t)
	run, err := f.svc.StartRun(ctx, sess.ID, "hello")
	if err != nil {
		t.Fatal(err)
	}
	drain(run)
	f.svc.Persist(ctx, sess.ID)
	f.svc.FinishRun(sess.ID, run)
	if loaded, err := f.store.Load(t.Context(), sess.ID); err != nil || loaded.State != session.StateFailed {
		t.Fatalf("setup: session %v, %v; want it failed", loaded, err)
	}
	if got, ok := f.broker.find(t, sess.ID); !ok || !got.HoldsRefreshToken {
		t.Fatalf("setup: broker session %+v (%v), want one holding a refresh token", got, ok)
	}
	// The run entry's first open finds the refresh token; its second, after
	// the repair save, finds the broker session closed.
	var finds atomic.Int32
	f.broker.set(func(b *recordingBroker) {
		b.beforeFind = func(req identitybroker.FindSessionRequest) {
			if finds.Add(1) != 2 {
				return
			}
			open, ok, err := b.inner.FindSession(context.Background(), req)
			if err == nil && ok {
				_ = b.inner.CloseSession(context.Background(), identitybroker.CloseSessionRequest{SessionID: open.ID, Reason: identitybroker.ReasonSessionClosed})
			}
		}
	})
	exchanges := f.as1.exchanges()
	presented := f.withinBearer(t, spent, func(ctx context.Context) { err = runToEnd(ctx, t, f.svc, sess.ID) })
	if errors.Is(err, server.ErrBearerRejected) {
		t.Fatalf("run = %v: a tagged 401 after the repair save", err)
	}
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if finds.Load() < 2 {
		t.Fatalf("the run looked up the broker session %d times; the close never happened", finds.Load())
	}
	if presented != 0 || f.as1.exchanges() != exchanges {
		t.Fatalf("the run presented its token %d times (%d new exchanges), want none", presented, f.as1.exchanges()-exchanges)
	}
	if got, ok := f.broker.find(t, sess.ID); !ok || got.HoldsRefreshToken {
		t.Fatalf("broker session after the run = %+v (%v), want a new one holding no refresh token", got, ok)
	}
}

// TestIdentityBrokerRegistrationRefusalKeepsItsMapping proves the broker's
// reasons map to the new client outcomes only for the session open: a
// registration refused with one keeps the internal error, which #2552 owns.
func TestIdentityBrokerRegistrationRefusalKeepsItsMapping(t *testing.T) {
	for _, reason := range []identitybroker.Reason{identitybroker.ReasonSessionOwned, identitybroker.ReasonSignedOut, identitybroker.ReasonTokenUsed} {
		t.Run(string(reason), func(t *testing.T) {
			broker := newRecordingBroker()
			svc := newIdentityBrokerService(t, broker, mockllm.New(mockllm.TextTurn("must not run")))
			ctx := aliceContext(t)
			sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			broker.set(func(b *recordingBroker) {
				b.registerErr = identitybroker.ReasonError(reason, "test broker refuses the registration")
			})
			// A credential held from the create would skip registration.
			lost := wantBrokerSession(t, broker, sess)
			if err := broker.inner.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: lost.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
				t.Fatal(err)
			}
			err = runToEnd(ctx, t, svc, sess.ID)
			for _, newer := range []error{server.ErrBearerRejected, server.ErrSignInRequired, server.ErrIdentityBrokerSessionRefused} {
				if errors.Is(err, newer) {
					t.Fatalf("registration refused with %s = %v, want it kept off the session-open outcomes", reason, err)
				}
			}
			if !errors.Is(err, server.ErrInternal) {
				t.Fatalf("registration refused with %s = %v, want ErrInternal", reason, err)
			}
		})
	}
}

// TestIdentityBrokerLostCreateRaceWithASharedBroker is the lost-race test with
// both replicas on one broker: the loser closes only the broker session it
// opened, by its ID, and the winner's stays open.
func TestIdentityBrokerLostCreateRaceWithASharedBroker(t *testing.T) {
	winner := newSessionOpenFixture(t, mockllm.New())
	loser := newSessionOpenFixture(t, mockllm.New(), func(cfg *server.Config) {
		cfg.Store = winner.store
		cfg.IdentityBroker = winner.broker
	})
	loser.store, loser.broker, loser.as1 = winner.store, winner.broker, winner.as1
	create := func(f *sessionOpenFixture) (*session.Session, error) {
		var sess *session.Session
		var err error
		f.within(t, func(ctx context.Context) {
			sess, err = f.svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("dup"))
		})
		return sess, err
	}
	var loserBroker string
	var won *session.Session
	var wonErr error
	// Only the loser's broker open triggers the winner's create; the winner's
	// own opens re-enter this hook and pass through.
	var triggered atomic.Bool
	winner.broker.set(func(b *recordingBroker) {
		b.afterOpen = func(req identitybroker.OpenSessionRequest) {
			if !triggered.CompareAndSwap(false, true) {
				return
			}
			open, _, _ := b.inner.FindSession(context.Background(), identitybroker.FindSessionRequest{RootHostSessionID: req.HostSessionID})
			loserBroker = open.ID
			// The winner creates while the loser is between its broker open and
			// its save.
			won, wonErr = create(winner)
		}
	})
	_, lostErr := create(loser)
	if wonErr != nil || won == nil {
		t.Fatalf("the winning create = %v, %v", won, wonErr)
	}
	if !errors.Is(lostErr, server.ErrInvalidArgument) || !strings.Contains(lostErr.Error(), "already exists") {
		t.Fatalf("the losing create = %v, want ErrInvalidArgument for an existing session ID", lostErr)
	}
	open, ok := winner.broker.find(t, "dup")
	if !ok || open.Incarnation != string(won.Incarnation()) {
		t.Fatalf("broker session for dup after the race = %+v (%v), want the winner's", open, ok)
	}
	for _, c := range winner.broker.closeRequests() {
		if c.SessionID == open.ID {
			t.Fatalf("a create closed the winner's broker session %s", open.ID)
		}
	}
	closedLosers := 0
	for _, c := range winner.broker.closeRequests() {
		if c.SessionID == loserBroker {
			closedLosers++
		}
	}
	if loserBroker == "" || closedLosers == 0 {
		t.Fatalf("the loser's broker session %q was not closed by ID: closes %+v", loserBroker, winner.broker.closeRequests())
	}
}

// TestIdentityBrokerExplicitIDHeldByAnotherOwner proves a create naming an
// explicit ID that only another user's broker session holds is refused
// exactly as a create naming another user's saved session is, saving nothing
// and leaving that broker session alone.
func TestIdentityBrokerExplicitIDHeldByAnotherOwner(t *testing.T) {
	bob := &session.Principal{Issuer: brokerAlice.Issuer, Subject: "bob-117", GrantType: session.GrantTypeUser}
	createAsBob := func(t *testing.T, f *sessionOpenFixture) error {
		t.Helper()
		tok := accessTokenFor(bob, "jti-bob")
		f.tokens[tok] = *bob
		var err error
		withinRequest(t, "unary", f.auth, tok, func(ctx context.Context) {
			_, err = f.svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("taken"))
		})
		return err
	}

	// Alice's broker session holds the ID; no session is saved under it.
	brokerOnly := newSessionOpenFixture(t, mockllm.New())
	alices, err := brokerOnly.broker.inner.OpenSession(t.Context(), identitybroker.OpenSessionRequest{
		HostSessionID: "taken", Incarnation: string(session.NewIncarnationID()),
		Owner: identitybroker.Owner{Issuer: brokerAlice.Issuer, Subject: brokerAlice.Subject},
	})
	if err != nil {
		t.Fatal(err)
	}
	heldErr := createAsBob(t, brokerOnly)
	if state := brokerOnly.state(t); state != "" {
		t.Fatalf("the refused create saved:\n%s", state)
	}
	if got, ok := brokerOnly.broker.find(t, "taken"); !ok || got.ID != alices.ID {
		t.Fatalf("Alice's broker session after Bob's create = %+v (%v), want it untouched", got, ok)
	}
	if brokerOnly.as1.exchanges() != 0 {
		t.Fatal("Bob's token was presented")
	}

	// A plain collision: Alice's saved session holds the ID, with no broker
	// session for it.
	saved := newSessionOpenFixture(t, mockllm.New())
	existing := session.New("taken", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(1, 0))
	if err := existing.RestoreLabels(brokerAlice, session.Authority{}); err != nil {
		t.Fatal(err)
	}
	if err := saved.store.Create(t.Context(), existing); err != nil {
		t.Fatal(err)
	}
	plainErr := createAsBob(t, saved)

	if heldErr == nil || plainErr == nil || heldErr.Error() != plainErr.Error() ||
		!errors.Is(heldErr, server.ErrNotFound) || !errors.Is(plainErr, server.ErrNotFound) {
		t.Fatalf("create of an ID held by another user's broker session = %v; plain collision = %v; want the same error", heldErr, plainErr)
	}
}

// TestIdentityBrokerForkClosesItsBrokerSessionWhenTheSuccessorIsNotSaved
// proves a fork closes the broker session it opened before saving when the
// save then fails, here because the successor's ID turns out to be taken.
func TestIdentityBrokerForkClosesItsBrokerSessionWhenTheSuccessorIsNotSaved(t *testing.T) {
	f := newSessionOpenFixture(t, mockllm.New())
	source, err := f.svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var successorHost session.SessionID
	f.broker.set(func(b *recordingBroker) {
		b.afterOpen = func(req identitybroker.OpenSessionRequest) {
			if req.HostSessionID == string(source.ID) || successorHost != "" {
				return
			}
			successorHost = session.SessionID(req.HostSessionID)
			// Something saves under the successor's ID before the fork does.
			placeholder := session.New(successorHost, session.ModeDefault, source.EnvironmentRef, session.Limits{}, time.Unix(1, 0))
			if err := f.store.Save(context.Background(), placeholder); err != nil {
				t.Error(err)
			}
		}
	})
	closes := f.broker.closeCount()
	var successor session.SessionID
	f.within(t, func(ctx context.Context) {
		successor, err = f.svc.ForkSessionSuccessor(ctx, server.ForkSuccessorRequest{Source: source.ID})
	})
	if successor != "" || !errors.Is(err, port.ErrSessionAlreadyExists) {
		t.Fatalf("fork onto a taken ID = %q, %v; want no successor and ErrSessionAlreadyExists", successor, err)
	}
	if successorHost == "" {
		t.Fatal("the fork opened no broker session for its successor")
	}
	if open, ok := f.broker.find(t, successorHost); ok {
		t.Fatalf("the unsaved successor's broker session %+v is still open", open)
	}
	if n := f.broker.closeCount() - closes; n != 1 {
		t.Fatalf("the fork closed %d broker sessions, want exactly its own", n)
	}
}

// TestIdentityBrokerRefusalTextIsFixed proves the error text clients see for
// a broker refusal at session open names neither the broker's reason nor the
// broker call: the reason stays in the server's diagnostics.
func TestIdentityBrokerRefusalTextIsFixed(t *testing.T) {
	leaks := []string{"token_used", "subject_invalid", "subject_token_invalid", "signed_out", "owner_mismatch", "invalid_client", "invalid_request", "identity broker open", "open:"}
	for _, tc := range []struct {
		name       string
		refuse     func(*fakeAS1)
		otherSubID bool
	}{
		{name: "token_used", refuse: func(a *fakeAS1) { a.refuseWith("token_used") }},
		{name: "subject_invalid", refuse: func(a *fakeAS1) { a.refuseWith("subject_token_invalid") }},
		{name: "invalid_request with no reason", refuse: func(a *fakeAS1) {
			a.setRefusal(identitybroker.NewServerRefusal(http.StatusBadRequest, "invalid_request", ""))
		}},
		{name: "signed_out", refuse: func(a *fakeAS1) { a.refuseWith("signed_out") }},
		{name: "owner_mismatch", refuse: func(*fakeAS1) {}, otherSubID: true},
		{name: "invalid_client", refuse: func(a *fakeAS1) {
			a.setRefusal(identitybroker.NewServerRefusal(http.StatusUnauthorized, "invalid_client", ""))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSessionOpenFixture(t, mockllm.New())
			tc.refuse(f.as1)
			bearer := func() string {
				if !tc.otherSubID {
					return f.token()
				}
				tok := accessTokenFor(&session.Principal{Issuer: brokerAlice.Issuer, Subject: "bob-117"}, fmt.Sprintf("jti-mismatch-%d", f.next))
				f.next++
				f.tokens[tok] = *brokerAlice
				return tok
			}
			client, cleanup := dialGRPCSecure(t, f.svc, f.auth)
			t.Cleanup(cleanup)
			_, err := client.CreateSession(bearerCtx(t.Context(), bearer()), &mecatlv1.CreateSessionRequest{})
			st, ok := status.FromError(err)
			if !ok || st.Code() == codes.OK {
				t.Fatalf("gRPC create = %v, want a refusal", err)
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+bearer())
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			f.auth.Middleware(server.NewHTTPHandler(f.svc)).ServeHTTP(rec, req)
			var problem struct {
				Detail string `json:"detail"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil || problem.Detail == "" {
				t.Fatalf("HTTP create body %q: %v", rec.Body.String(), err)
			}
			for _, leak := range leaks {
				if strings.Contains(st.Message(), leak) || strings.Contains(problem.Detail, leak) {
					t.Fatalf("client-visible text names %q: gRPC %q, HTTP %q", leak, st.Message(), problem.Detail)
				}
			}
		})
	}
}
