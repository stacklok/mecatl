//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
)

const (
	refreshHelperRoot = "MECATL_CHATGPT_REFRESH_HELPER_ROOT"
	refreshHelperURL  = "MECATL_CHATGPT_REFRESH_HELPER_URL"
	refreshHelperNow  = "MECATL_CHATGPT_REFRESH_HELPER_NOW"
)

// TestChatGPTRefreshHelper runs in a child process: it waits for "go" on
// stdin, then asks a TokenSource over the shared root for an access token,
// with the token endpoint routed to the parent's loopback server.
func TestChatGPTRefreshHelper(t *testing.T) {
	root := os.Getenv(refreshHelperRoot)
	if root == "" {
		t.Skip("helper process only")
	}
	server, err := url.Parse(os.Getenv(refreshHelperURL))
	if err != nil {
		t.Fatal(err)
	}
	sec, err := strconv.ParseInt(os.Getenv(refreshHelperNow), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	base := &http.Transport{DisableKeepAlives: true}
	defer base.CloseIdleConnections()
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != TokenEndpoint {
			return nil, errors.New("unexpected request")
		}
		routed := r.Clone(r.Context())
		routed.URL.Scheme, routed.URL.Host, routed.Host = server.Scheme, server.Host, ""
		return base.RoundTrip(routed)
	})
	s, err := NewTokenSource(TokenSourceOptions{
		Root: root, Transport: transport, Keyring: &spyKeyring{fail: true},
		Now: func() time.Time { return time.Unix(sec, 0).UTC() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	fmt.Fprintln(os.Stdout, "ready")
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	tok, err := s.AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "token="+tok)
}

// Two processes sharing a root serialize refresh on .chatgpt-store.lock: one
// calls the token endpoint and both obtain the rotated access token.
func TestTokenSourceRefreshAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	root := newRoot(t)
	if err := withStoreLock(ctx, root, true, func(string, *os.Root) error { return nil }); err != nil {
		t.Fatal(err)
	}
	store, _, err := credentialbackend.ResolveAndOpen(ctx, root, credentialbackend.ModeFile, backendConfig(&spyKeyring{fail: true}))
	if err != nil {
		t.Fatal(err)
	}
	b := seedBundle()
	b.expiresAt = testEpoch.Add(time.Minute)
	data, err := encodeTokenBundle(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, []byte(testClientID), data, nil); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	if err := withStoreLock(ctx, root, false, func(_ string, h *os.Root) error {
		return writeRegistrations(h, registrations{
			Version: 1, ActiveClientID: testClientID, Registrations: map[string]registration{testClientID: seedRegistration()},
		})
	}); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var mu sync.Mutex
	var problems []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		report := func(p string) {
			mu.Lock()
			defer mu.Unlock()
			problems = append(problems, p)
		}
		if err := r.ParseForm(); err != nil || r.URL.Path != "/api/accounts/oauth/token" ||
			r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != "rt-seed" {
			report(fmt.Sprintf("unexpected token request %s %v", r.URL.Path, err))
		}
		// The refreshing child holds the store lock across the token call.
		lockCtx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
		defer cancel()
		if err := withStoreLock(lockCtx, root, false, func(string, *os.Root) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
			report(fmt.Sprintf("store lock not held during refresh: %v", err))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustJSON(t, refreshed()))
	}))
	defer server.Close()

	type child struct {
		cmd     *exec.Cmd
		stdin   io.WriteCloser
		scanner *bufio.Scanner
	}
	var children []child
	for range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestChatGPTRefreshHelper$") // #nosec G204 -- fixed current test binary and fixed argument.
		cmd.Env = []string{
			refreshHelperRoot + "=" + root, refreshHelperURL + "=" + server.URL,
			refreshHelperNow + "=" + strconv.FormatInt(testEpoch.Unix(), 10),
			"HOME=" + t.TempDir(), "GORACE=atexit_sleep_ms=0",
		}
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		scanner := bufio.NewScanner(stdout)
		if !scanner.Scan() || scanner.Text() != "ready" {
			t.Fatalf("helper handshake: %q %v", scanner.Text(), scanner.Err())
		}
		children = append(children, child{cmd: cmd, stdin: stdin, scanner: scanner})
	}
	for _, c := range children {
		if _, err := fmt.Fprintln(c.stdin, "go"); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range children {
		var token string
		for c.scanner.Scan() {
			if v, ok := strings.CutPrefix(c.scanner.Text(), "token="); ok {
				token = v
			}
		}
		if err := c.cmd.Wait(); err != nil {
			t.Fatalf("helper %d: %v", i, err)
		}
		if token != "at-new" {
			t.Fatalf("helper %d token = %q", i, token)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(problems) != 0 {
		t.Fatal(problems)
	}
}
