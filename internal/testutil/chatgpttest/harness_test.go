package chatgpttest_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

func TestHarnessLoginConsentAndLogout(t *testing.T) {
	h := chatgpttest.New(t)
	h.Set(func(k *chatgpttest.Knobs) { k.Scope = chatgpttest.ScopeWithoutPlanUsage })
	res, err := chatgpt.Login(context.Background(), h.LoginOptions())
	if !errors.Is(err, chatgpt.ErrPlanUsageNotEnabled) || res.ClientID != chatgpttest.ClientID || res.Email != chatgpttest.Email {
		t.Fatalf("Login = %+v, %v; want plan usage disabled", res, err)
	}
	h.Set(func(k *chatgpttest.Knobs) { k.Scope = strings.Join(chatgpt.DefaultScopes, " ") })
	if _, err := chatgpt.Login(context.Background(), h.LoginOptions()); err != nil {
		t.Fatalf("consent Login: %v", err)
	}
	urls := h.Snapshot().AuthorizeURLs
	if len(urls) != 2 || urls[0].Query().Has("prompt") || urls[1].Query().Get("prompt") != "consent" {
		t.Fatalf("authorize URLs = %v, want consent on the second", urls)
	}
	if st, err := chatgpt.InspectStatus(h.Root); err != nil || st.State != chatgpt.StateActive {
		t.Fatalf("status = %+v, %v", st, err)
	}

	h.Set(func(k *chatgpttest.Knobs) { k.RevokeStatus = http.StatusBadRequest })
	out, err := chatgpt.Logout(context.Background(), h.LogoutOptions())
	if err != nil || out.RevocationConfirmed || !out.HadTokens || len(h.Snapshot().Revocations) != 1 {
		t.Fatalf("Logout = %+v, %v, revocations=%d; want one unconfirmed", out, err, len(h.Snapshot().Revocations))
	}
	h.Enroll(chatgpt.StateActive)
	h.Set(func(k *chatgpttest.Knobs) { k.RevokeStatus = 0 })
	if out, err := chatgpt.Logout(context.Background(), h.LogoutOptions()); err != nil || !out.RevocationConfirmed {
		t.Fatalf("Logout = %+v, %v; want confirmed", out, err)
	}
}

func TestHarnessNoBrowserAndEmptyEmail(t *testing.T) {
	h := chatgpttest.New(t)
	h.Set(func(k *chatgpttest.Knobs) { k.Email = "" })
	var out bytes.Buffer
	opts := h.LoginOptions()
	opts.NoBrowser, opts.URLWriter = true, h.NoBrowserWriter(&out)
	opts.Launcher = nil
	res, err := chatgpt.Login(context.Background(), opts)
	if err != nil || res.Email != "" {
		t.Fatalf("Login = %+v, %v", res, err)
	}
	urls := h.Snapshot().AuthorizeURLs
	if len(urls) != 1 || !strings.Contains(out.String(), urls[0].String()) {
		t.Fatalf("output %q does not carry the completed URL %v", out.String(), urls)
	}
}

func TestHarnessFailureKnobs(t *testing.T) {
	t.Run("callback error", func(t *testing.T) {
		h := chatgpttest.New(t)
		h.Set(func(k *chatgpttest.Knobs) { k.Callback = chatgpttest.ErrorCallback("access_denied", "denied by user") })
		_, err := chatgpt.Login(context.Background(), h.LoginOptions())
		var ae *oauthlogin.AuthorizationErrorResponse
		if !errors.As(err, &ae) || ae.Code != "access_denied" {
			t.Fatalf("err = %v, want access_denied", err)
		}
	})
	t.Run("launch error", func(t *testing.T) {
		h := chatgpttest.New(t)
		h.Set(func(k *chatgpttest.Knobs) { k.LaunchErr = oauthlogin.ErrBrowserLaunch })
		var selected []credentialbackend.Selection
		opts := h.LoginOptions()
		opts.OnBackendSelected = func(s credentialbackend.Selection) { selected = append(selected, s) }
		if _, err := chatgpt.Login(context.Background(), opts); !errors.Is(err, oauthlogin.ErrBrowserLaunch) {
			t.Fatalf("err = %v, want ErrBrowserLaunch", err)
		}
		if len(selected) != 1 || selected[0].Backend != credentialbackend.BackendKeyring || len(h.Snapshot().AuthorizeURLs) != 1 {
			t.Fatalf("selected = %+v, authorize URLs = %d", selected, len(h.Snapshot().AuthorizeURLs))
		}
	})
	t.Run("keyring failure", func(t *testing.T) {
		h := chatgpttest.New(t)
		h.Keyring.Fail = true
		if _, err := chatgpt.Login(context.Background(), h.LoginOptions()); !errors.Is(err, chatgpt.ErrKeyUnavailable) {
			t.Fatalf("err = %v, want ErrKeyUnavailable", err)
		}
		if h.Keyring.Calls() == 0 || len(h.Snapshot().AuthorizeURLs) != 0 {
			t.Fatalf("keyring calls = %d, authorize URLs = %d", h.Keyring.Calls(), len(h.Snapshot().AuthorizeURLs))
		}
	})
	t.Run("non-loopback redirect_uri refused", func(t *testing.T) {
		h := chatgpttest.New(t)
		for _, bad := range []string{
			chatgpt.AuthorizeEndpoint + "?redirect_uri=https://evil.example/auth/callback&state=s",
			chatgpt.AuthorizeEndpoint + "?redirect_uri=http://127.0.0.1:0/auth/callback&state=s",
			chatgpt.AuthorizeEndpoint + "?redirect_uri=http://127.0.0.1:8080/other&state=s",
		} {
			if err := h.CompleteAuthorizeURL(context.Background(), bad); err == nil {
				t.Errorf("CompleteAuthorizeURL(%q) succeeded, want refusal", bad)
			}
		}
	})
}
