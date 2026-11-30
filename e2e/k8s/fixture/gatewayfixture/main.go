// Command gatewayfixture is a Kind-suite fixture, not a supported daemon. It
// serves one of two roles behind TLS for the embedded MCP gateway's protected
// upstream: provider, a minimal OAuth 2.0 authorization server with a login
// form a test's HTTP browser fills in, and backend, a protected Streamable
// HTTP MCP server with an echo tool. Each role exposes a /test/ endpoint that
// reports what it issued or received.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultListenAddress = ":8443"
	accessTokenLifetime  = time.Hour
	maxFormBytes         = 64 << 10
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("gatewayfixture", flag.ContinueOnError)
	role := flags.String("role", "", "provider or backend")
	listenAddress := flags.String("listen", defaultListenAddress, "HTTPS listen address")
	certFile := flags.String("tls-cert", "", "PEM server certificate")
	keyFile := flags.String("tls-key", "", "PEM server private key")
	clientID := flags.String("client-id", "", "provider: the one registered client's ID")
	clientSecretFile := flags.String("client-secret-file", "", "provider: file holding that client's secret")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *certFile == "" || *keyFile == "" {
		return errors.New("--tls-cert and --tls-key are required")
	}
	logger := log.New(os.Stderr, "gatewayfixture: ", log.LstdFlags)
	var handler http.Handler
	switch *role {
	case "provider":
		if *clientID == "" || *clientSecretFile == "" {
			return errors.New("--client-id and --client-secret-file are required for --role provider")
		}
		secret, err := os.ReadFile(*clientSecretFile)
		if err != nil {
			return fmt.Errorf("read client secret: %w", err)
		}
		trimmed := strings.TrimSpace(string(secret))
		if trimmed == "" {
			return errors.New("client secret file is empty")
		}
		handler = newProvider(*clientID, trimmed)
	case "backend":
		handler = newBackend()
	default:
		return fmt.Errorf("--role must be provider or backend, got %q", *role)
	}
	certificate, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		return fmt.Errorf("load TLS keypair: %w", err)
	}
	server := &http.Server{
		Addr:              *listenAddress,
		Handler:           logRequests(logger, handler),
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}},
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          logger,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	logger.Printf("serving role %s on %s", *role, *listenAddress)
	if err := server.ListenAndServeTLS("", ""); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// logRequests logs each request's method and path; never its query, headers,
// or body, which carry codes, secrets, and tokens.
func logRequests(logger *log.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

// grant is what an authorization code or refresh token stands for.
type grant struct {
	username, redirectURI, challenge, scope string
}

// issuedToken is one access token the provider issued, for /test/issued.
type issuedToken struct {
	Username    string `json:"username"`
	AccessToken string `json:"access_token"`
}

type provider struct {
	clientID, clientSecret string

	mu      sync.Mutex
	codes   map[string]grant
	refresh map[string]grant
	issued  []issuedToken
}

func newProvider(clientID, clientSecret string) http.Handler {
	p := &provider{clientID: clientID, clientSecret: clientSecret, codes: map[string]grant{}, refresh: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /authorize", p.loginPage)
	mux.HandleFunc("POST /authorize", p.login)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /test/issued", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		issued := slices.Clone(p.issued)
		p.mu.Unlock()
		writeJSON(w, http.StatusOK, nonNil(issued))
	})
	return mux
}

var loginTemplate = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html><head><title>Fixture provider sign-in</title></head><body>
<form method="post" action="/authorize">
{{range .}}<input type="hidden" name="{{.Name}}" value="{{.Value}}">
{{end}}<label>Username <input type="text" name="username"></label>
<button type="submit">Sign in</button>
</form>
</body></html>
`))

type hiddenField struct{ Name, Value string }

// validateAuthorization checks the authorization request's parameters, from
// the query or the posted form.
func (p *provider) validateAuthorization(params url.Values) error {
	if params.Get("response_type") != "code" {
		return errors.New("response_type must be code")
	}
	if params.Get("client_id") != p.clientID {
		return errors.New("unknown client_id")
	}
	redirect, err := url.Parse(params.Get("redirect_uri"))
	if err != nil || !redirect.IsAbs() || redirect.Fragment != "" {
		return errors.New("redirect_uri must be an absolute URL")
	}
	if params.Get("code_challenge") != "" && params.Get("code_challenge_method") != "S256" {
		return errors.New("code_challenge_method must be S256")
	}
	return nil
}

func (p *provider) loginPage(w http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()
	if err := p.validateAuthorization(params); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	names := make([]string, 0, len(params))
	for name := range params {
		if name != "username" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	fields := make([]hiddenField, 0, len(names))
	for _, name := range names {
		fields = append(fields, hiddenField{Name: name, Value: params.Get(name)})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = loginTemplate.Execute(w, fields)
}

func (p *provider) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	params := r.PostForm
	if err := p.validateAuthorization(params); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	username := strings.TrimSpace(params.Get("username"))
	if username == "" {
		http.Error(w, "username is required", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	p.mu.Lock()
	p.codes[code] = grant{
		username: username, redirectURI: params.Get("redirect_uri"),
		challenge: params.Get("code_challenge"), scope: params.Get("scope"),
	}
	p.mu.Unlock()
	back, _ := url.Parse(params.Get("redirect_uri")) // validated above
	query := back.Query()
	query.Set("code", code)
	if state := params.Get("state"); state != "" {
		query.Set("state", state)
	}
	back.RawQuery = query.Encode()
	//nolint:gosec // G710: a test provider redirecting to its client's redirect_uri, as any OAuth provider does.
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// authenticateClient accepts client_secret_basic and client_secret_post.
func (p *provider) authenticateClient(r *http.Request) bool {
	id, secret, basic := r.BasicAuth()
	if basic {
		// RFC 6749 §2.3.1: the client form-encodes its ID and secret.
		var err error
		if id, err = url.QueryUnescape(id); err != nil {
			return false
		}
		if secret, err = url.QueryUnescape(secret); err != nil {
			return false
		}
	} else {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	return subtle.ConstantTimeCompare([]byte(id), []byte(p.clientID)) == 1 &&
		subtle.ConstantTimeCompare([]byte(secret), []byte(p.clientSecret)) == 1
}

func (p *provider) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if !p.authenticateClient(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="gatewayfixture"`)
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	form := r.PostForm
	p.mu.Lock()
	defer p.mu.Unlock()
	var g grant
	var refreshToken string
	switch form.Get("grant_type") {
	case "authorization_code":
		var ok bool
		g, ok = p.codes[form.Get("code")]
		delete(p.codes, form.Get("code")) // one-time, even when the exchange fails
		if !ok || (form.Has("redirect_uri") && form.Get("redirect_uri") != g.redirectURI) || !pkceMatches(g.challenge, form.Get("code_verifier")) {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		refreshToken = "gatewayfixture-refresh-" + rand.Text()
		p.refresh[refreshToken] = g
	case "refresh_token":
		var ok bool
		refreshToken = form.Get("refresh_token")
		if g, ok = p.refresh[refreshToken]; !ok {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	access := "gatewayfixture-access-" + rand.Text()
	p.issued = append(p.issued, issuedToken{Username: g.username, AccessToken: access})
	body := map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": int(accessTokenLifetime / time.Second),
		"refresh_token": refreshToken,
	}
	if g.scope != "" {
		body["scope"] = g.scope
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, body)
}

// pkceMatches reports whether verifier answers an S256 challenge; with no
// challenge there is nothing to verify.
func pkceMatches(challenge, verifier string) bool {
	if challenge == "" {
		return true
	}
	sum := sha256.Sum256([]byte(verifier))
	return verifier != "" && subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

func oauthError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

// toolCall is one tools/call the backend ran, for /test/calls.
type toolCall struct {
	Authorization string `json:"authorization"`
	Tool          string `json:"tool"`
}

type backend struct {
	mu    sync.Mutex
	calls []toolCall
}

func newBackend() http.Handler {
	b := &backend{}
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "calendar", Version: "v1"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "echo"}, func(_ context.Context, req *mcpsdk.CallToolRequest, _ map[string]any) (*mcpsdk.CallToolResult, any, error) {
		b.mu.Lock()
		b.calls = append(b.calls, toolCall{Authorization: req.Extra.Header.Get("Authorization"), Tool: req.Params.Name})
		b.mu.Unlock()
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echoed"}}}, nil, nil
	})
	mcp := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", requireBearer(mcp))
	mux.HandleFunc("GET /test/calls", func(w http.ResponseWriter, _ *http.Request) {
		b.mu.Lock()
		calls := slices.Clone(b.calls)
		b.mu.Unlock()
		writeJSON(w, http.StatusOK, nonNil(calls))
	})
	return mux
}

// requireBearer refuses a request without a bearer token, as a protected
// MCP server does. It does not validate the token; the test compares the
// recorded bearers with the provider's issued tokens.
func requireBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gatewayfixture"`)
			http.Error(w, "bearer token required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
