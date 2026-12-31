//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

// spyKeyring is an in-memory keyring recording every account it is asked for.
type spyKeyring struct {
	mu       sync.Mutex
	values   map[string]string
	accounts []string
	gets     int
	fail     bool
}

func (k *spyKeyring) Get(_, account string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.accounts = append(k.accounts, account)
	k.gets++
	if k.fail {
		return "", errors.New("fixture keyring refused")
	}
	v, ok := k.values[account]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

func (k *spyKeyring) Set(_, account, value string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.accounts = append(k.accounts, account)
	if k.fail {
		return errors.New("fixture keyring refused")
	}
	if k.values == nil {
		k.values = map[string]string{}
	}
	k.values[account] = value
	return nil
}

func (k *spyKeyring) getCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.gets
}

// resetKeys replaces every stored key with fresh random material, as a lost
// or reset OS keyring entry would.
func (k *spyKeyring) resetKeys(t *testing.T) {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.values) == 0 {
		t.Fatal("no keyring entries to reset")
	}
	for account := range k.values {
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		k.values[account] = base64.RawStdEncoding.EncodeToString(key)
	}
}

// clearKeys removes every stored key, simulating a deleted OS keyring entry.
func (k *spyKeyring) clearKeys(t *testing.T) {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.values) == 0 {
		t.Fatal("no keyring entries to clear")
	}
	clear(k.values)
}

func (k *spyKeyring) calls() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.accounts...)
}

func newRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "chatgpt")
}

func openRoot(t *testing.T, root string) *os.Root {
	t.Helper()
	_, handle, err := credentialbackend.OpenPrivateRoot(root, true)
	if err != nil {
		t.Fatalf("OpenPrivateRoot: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	return handle
}

func writeRaw(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	_ = os.Remove(path)
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestBackendConfig(t *testing.T) {
	cfg := backendConfig(nil)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	// DeepEqual treats func fields as equal only when both are nil, so this
	// also pins LegacyEvidence == nil.
	want := credentialbackend.Config{
		ErrorPrefix:          "chatgpt",
		Namespace:            "mecatl/chatgpt/siwc/v1",
		KeyringService:       "mecatl.chatgpt.siwc",
		KeyringAccountPrefix: "encrypted-store-key/v1",
		KeyringAccountDomain: "mecatl/chatgpt/keyring-account/v1\x00",
		MarkerFile:           "chatgpt-credential-backend.json",
		LockFile:             ".chatgpt-store-key.lock",
		TempPrefix:           ".chatgpt-backend-*",
		PlainDir:             "chatgpt-plaintext",
		LegacyKeyringAccount: "",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("backendConfig(nil) = %+v", cfg)
	}
	kr := &spyKeyring{}
	if got := backendConfig(kr).Keyring; got != kr {
		t.Fatalf("Keyring = %v", got)
	}

	// The derived keyring account is disjoint from clientauth's for one root.
	// clientauth's identity is mirrored here (pinned in clientauth's tests)
	// rather than imported.
	clientauthCfg := credentialbackend.Config{
		ErrorPrefix: "clientauth", Namespace: "mecatl/clientauth/oidc/v1", KeyringService: "mecatl.mecatui.clientauth",
		KeyringAccountPrefix: "encrypted-store-key/v1", KeyringAccountDomain: "mecatl/clientauth/keyring-account/v1\x00",
		MarkerFile: "clientauth-credential-backend.json", LockFile: ".clientauth-store-key.lock",
		TempPrefix: ".clientauth-backend-*", PlainDir: "clientauth-plaintext",
	}
	root := newRoot(t)
	var accounts []string
	for _, c := range []credentialbackend.Config{backendConfig(nil), clientauthCfg} {
		spy := &spyKeyring{}
		c.Keyring = spy
		store, _, err := credentialbackend.ResolveAndOpen(context.Background(), root, credentialbackend.ModeKeyring, c)
		if err != nil {
			t.Fatal(err)
		}
		_ = store.Close()
		calls := spy.calls()
		if len(calls) == 0 {
			t.Fatal("keyring not reached")
		}
		accounts = append(accounts, calls[0])
	}
	if accounts[0] == accounts[1] || !strings.HasPrefix(accounts[0], "encrypted-store-key/v1/root-") {
		t.Fatalf("keyring accounts = %q", accounts)
	}
	for _, name := range []string{storeLockFile, registrationsFile, hostFile} {
		if name == cfg.MarkerFile || name == cfg.LockFile || name == cfg.PlainDir {
			t.Fatalf("%s collides with backend files", name)
		}
	}
}

// RFC 7517 Appendix A.1 P-256 key; expected digest computed independently.
const (
	rfc7517X     = "MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4"
	rfc7517Y     = "4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM"
	rfc7517URN   = "urn:ietf:params:oauth:jwk-thumbprint:sha-256:cn-I_WNMClehiVp51i_0VpOENW1upEerA8sEam5hn-s"
	jwkCanonical = `{"crv":"P-256","kty":"EC","x":"%s","y":"%s"}`
)

func TestComputeP256JWKThumbprintVector(t *testing.T) {
	x, _ := base64.RawURLEncoding.DecodeString(rfc7517X)
	y, _ := base64.RawURLEncoding.DecodeString(rfc7517Y)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		t.Fatal(err)
	}
	got, err := computeP256JWKThumbprint(pub)
	if err != nil || got != rfc7517URN {
		t.Fatalf("thumbprint = %q, %v; want %q", got, err, rfc7517URN)
	}
	if !validateHostID(got) {
		t.Fatal("vector URN rejected")
	}

	// A coordinate with a leading zero byte must still encode as 32 bytes.
	for i := 0; ; i++ {
		if i == 100000 {
			t.Fatal("no key with a leading-zero coordinate")
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		point, _ := key.PublicKey.Bytes()
		if point[1] != 0 && point[33] != 0 {
			continue
		}
		ex, ey := base64.RawURLEncoding.EncodeToString(point[1:33]), base64.RawURLEncoding.EncodeToString(point[33:])
		if len(ex) != 43 || len(ey) != 43 {
			t.Fatalf("coordinate encodings not 32 bytes: %q %q", ex, ey)
		}
		sum := sha256.Sum256(fmt.Appendf(nil, jwkCanonical, ex, ey))
		want := hostIDPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
		if got, err := computeP256JWKThumbprint(&key.PublicKey); err != nil || got != want {
			t.Fatalf("padded thumbprint = %q, %v; want %q", got, err, want)
		}
		break
	}

	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if _, err := computeP256JWKThumbprint(&p384.PublicKey); err == nil {
		t.Fatal("P-384 key accepted")
	}
	for _, bad := range []string{
		"", strings.TrimPrefix(rfc7517URN, hostIDPrefix),
		rfc7517URN + "A", rfc7517URN[:len(rfc7517URN)-1],
		strings.Replace(rfc7517URN, "sha-256", "sha-384", 1),
		rfc7517URN[:len(rfc7517URN)-1] + "=",
		rfc7517URN[:len(rfc7517URN)-1] + "t", // non-canonical trailing bits
	} {
		if validateHostID(bad) {
			t.Errorf("validateHostID(%q) = true", bad)
		}
	}
}

func TestHostIDLifecycle(t *testing.T) {
	ctx := context.Background()
	root := newRoot(t)
	ensure := func() (string, error) {
		var id string
		err := withStoreLock(ctx, root, true, func(_ string, h *os.Root) error {
			var err error
			id, err = ensureHostID(h)
			return err
		})
		return id, err
	}
	first, err := ensure()
	if err != nil || !validateHostID(first) {
		t.Fatalf("ensureHostID = %q, %v", first, err)
	}
	second, err := ensure()
	if err != nil || second != first {
		t.Fatalf("host ID changed: %q -> %q (%v)", first, second, err)
	}
	path := filepath.Join(root, hostFile)
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("host.json mode: %v %v", info, err)
	}
	if fi, _ := os.Stat(root); fi.Mode().Perm() != 0700 {
		t.Fatalf("root mode %v", fi.Mode())
	}
	if leftovers, _ := filepath.Glob(filepath.Join(root, stateTempPrefix+"*")); len(leftovers) != 0 {
		t.Fatalf("temp files left: %v", leftovers)
	}
	good, _ := os.ReadFile(path)

	for name, tc := range map[string]struct {
		data string
		mode os.FileMode
	}{
		"version":      {`{"version":2,"ext_agent_host_id":"` + first + `"}`, 0600},
		"bad id":       {`{"version":1,"ext_agent_host_id":"urn:x"}`, 0600},
		"unknown":      {`{"version":1,"ext_agent_host_id":"` + first + `","extra":1}`, 0600},
		"duplicate":    {`{"version":1,"version":1,"ext_agent_host_id":"` + first + `"}`, 0600},
		"trailing":     {string(good) + "{}", 0600},
		"corrupt":      {`{"version":1,`, 0600},
		"world":        {string(good), 0644},
		"group":        {string(good), 0640},
		"owner-exec":   {string(good), 0700},
		"empty object": {`{}`, 0600},
	} {
		t.Run(name, func(t *testing.T) {
			writeRaw(t, path, tc.data, tc.mode)
			if _, err := ensure(); !errors.Is(err, ErrStateInvalid) {
				t.Fatalf("err = %v; want ErrStateInvalid", err)
			}
		})
	}

	t.Run("symlink", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "host.json")
		writeRaw(t, target, string(good), 0600)
		_ = os.Remove(path)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if _, err := ensure(); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v; want ErrStateInvalid", err)
		}
	})
	t.Run("hardlink", func(t *testing.T) {
		writeRaw(t, path, string(good), 0600)
		if err := os.Link(path, filepath.Join(t.TempDir(), "alias")); err != nil {
			t.Skipf("hardlink: %v", err)
		}
		if _, err := ensure(); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v; want ErrStateInvalid", err)
		}
	})
}

func TestStoreRootValidation(t *testing.T) {
	ctx := context.Background()
	noop := func(string, *os.Root) error { return nil }
	if err := withStoreLock(ctx, "relative/root", true, noop); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("relative root: %v", err)
	}
	if err := withStoreLock(ctx, newRoot(t), false, noop); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing root without create: %v", err)
	}
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0755); err != nil {
		t.Fatal(err)
	}
	if err := withStoreLock(ctx, open, true, noop); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("0755 root: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	private := newRoot(t)
	_ = openRoot(t, private)
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	if err := withStoreLock(ctx, link, true, noop); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("symlink root: %v", err)
	}
	if _, err := InspectStatus(link); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("InspectStatus symlink root: %v", err)
	}
	// A shared lock file is refused rather than repaired.
	if err := os.WriteFile(filepath.Join(private, storeLockFile), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(private, storeLockFile), 0644); err != nil {
		t.Fatal(err)
	}
	if err := withStoreLock(ctx, private, false, noop); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("world-readable lock: %v", err)
	}
}

var testTime = time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

func testRegistrations() registrations {
	return registrations{
		Version:        1,
		ActiveClientID: "oaiapp_one",
		Registrations: map[string]registration{
			"oaiapp_one": {ClientID: "oaiapp_one", Issuer: Issuer, Subject: "user-1", Email: "one@example.com", PlanUsageEnabled: true, UpdatedAt: testTime},
			"oaiapp_two": {ClientID: "oaiapp_two", Issuer: Issuer, Subject: "user-2", SignedOut: true, UpdatedAt: testTime},
		},
	}
}

func TestRegistrationsRoundTripAndValidation(t *testing.T) {
	ctx := context.Background()
	root := newRoot(t)
	want := testRegistrations()
	if err := withStoreLock(ctx, root, true, func(_ string, h *os.Root) error { return writeRegistrations(h, want) }); err != nil {
		t.Fatal(err)
	}
	h := openRoot(t, root)
	got, err := readRegistrations(h)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v, %v; want %+v", got, err, want)
	}
	if info, _ := os.Lstat(filepath.Join(root, registrationsFile)); info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v", info.Mode())
	}
	good, _ := json.Marshal(want)
	reg := `{"client_id":"oaiapp_one","issuer":"https://auth.openai.com","subject":"s","email":"","plan_usage_enabled":true,"signed_out":false,"updated_at":"2026-12-31T00:00:00Z"}`
	doc := func(active, key, r string) string {
		return `{"version":1,"active_client_id":"` + active + `","registrations":{"` + key + `":` + r + `}}`
	}
	path := filepath.Join(root, registrationsFile)
	writeRaw(t, path, doc("oaiapp_one", "oaiapp_one", reg), 0600)
	if _, err := readRegistrations(h); err != nil {
		t.Fatalf("valid fixture rejected: %v", err)
	}
	for name, data := range map[string]string{
		"duplicate top":   `{"version":1,"version":1,"active_client_id":"","registrations":{}}`,
		"duplicate inner": doc("oaiapp_one", "oaiapp_one", strings.Replace(reg, `"subject":"s"`, `"subject":"s","subject":"t"`, 1)),
		"duplicate map":   `{"version":1,"active_client_id":"","registrations":{"oaiapp_one":` + reg + `,"oaiapp_one":` + reg + `}}`,
		"unknown top":     `{"version":1,"active_client_id":"","registrations":{},"x":1}`,
		"unknown inner":   doc("oaiapp_one", "oaiapp_one", strings.Replace(reg, `"subject"`, `"x":1,"subject"`, 1)),
		"version":         `{"version":2,"active_client_id":"","registrations":{}}`,
		"null map":        `{"version":1,"active_client_id":"","registrations":null}`,
		"key mismatch":    doc("oaiapp_x", "oaiapp_x", reg),
		"wrong issuer":    doc("oaiapp_one", "oaiapp_one", strings.Replace(reg, "https://auth.openai.com", "https://evil.example", 1)),
		"empty subject":   doc("oaiapp_one", "oaiapp_one", strings.Replace(reg, `"subject":"s"`, `"subject":""`, 1)),
		"dynamic client":  doc("", DynamicRegistrationClientID, strings.Replace(reg, "oaiapp_one", DynamicRegistrationClientID, 1)),
		"control client":  doc("", `oaiapp\u0001`, strings.Replace(reg, "oaiapp_one", `oaiapp\u0001`, 1)),
		"control email":   doc("oaiapp_one", "oaiapp_one", strings.Replace(reg, `"email":""`, `"email":"a\u001b[31m"`, 1)),
		"dangling active": doc("oaiapp_missing", "oaiapp_one", reg),
		"zero updated":    doc("oaiapp_one", "oaiapp_one", strings.Replace(reg, "2026-12-31T00:00:00Z", "0001-01-01T00:00:00Z", 1)),
		"trailing":        string(good) + " []",
	} {
		t.Run(name, func(t *testing.T) {
			writeRaw(t, path, data, 0600)
			if _, err := readRegistrations(h); !errors.Is(err, ErrStateInvalid) {
				t.Fatalf("err = %v; want ErrStateInvalid", err)
			}
		})
	}
	t.Run("permissions", func(t *testing.T) {
		writeRaw(t, path, string(good), 0644)
		if _, err := readRegistrations(h); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "r.json")
		writeRaw(t, target, string(good), 0600)
		_ = os.Remove(path)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if _, err := readRegistrations(h); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("write rejects invalid", func(t *testing.T) {
		bad := testRegistrations()
		bad.ActiveClientID = "oaiapp_missing"
		if err := writeRegistrations(h, bad); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestEmitWarning(t *testing.T) {
	emitWarning(nil, WarningRefreshConflictAdopted)
	var got []WarningKind
	emitWarning(func(k WarningKind) { got = append(got, k) }, WarningRefreshIDTokenSkipped)
	if !reflect.DeepEqual(got, []WarningKind{WarningRefreshIDTokenSkipped}) {
		t.Fatalf("got %v", got)
	}
	status := &StatusError{Code: 401}
	if status.Error() != "chatgpt: unexpected HTTP status 401" || status.StatusCode() != 401 {
		t.Fatal(status)
	}
}

func TestValidClientID(t *testing.T) {
	for _, ok := range []string{"oaiapp_abc", "a", "a b", "~!", strings.Repeat("x", credentialstore.MaxRecordKeyBytes)} {
		if !validClientID(ok) {
			t.Errorf("validClientID(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", " a", "a ", "a\tb", "a\x7f", "a\x00", "é", strings.Repeat("x", credentialstore.MaxRecordKeyBytes+1)} {
		if validClientID(bad) {
			t.Errorf("validClientID(%q) = true", bad)
		}
	}
	if !validClientID(DynamicRegistrationClientID) || validNewClientID(DynamicRegistrationClientID) || !validNewClientID("oaiapp_x") {
		t.Fatal("validNewClientID must reject only the dynamic placeholder")
	}
}

// TestPassiveStatusIsFilesystemOnly proves inspection never consults the
// keyring or D-Bus: the spy keyring sees no calls and D-Bus is unreachable.
func TestPassiveStatusIsFilesystemOnly(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/mecatl-test-bus")
	ctx := context.Background()

	missing := newRoot(t)
	if ok, err := HasRegistration(missing); ok || err != nil {
		t.Fatalf("missing root: %v %v", ok, err)
	}
	if st, err := InspectStatus(missing); err != nil || st != (Status{State: StateNotEnrolled}) {
		t.Fatalf("missing root status: %+v %v", st, err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("passive inspection created the root")
	}

	for _, backend := range []credentialbackend.Backend{credentialbackend.BackendKeyring, credentialbackend.BackendFile} {
		t.Run(string(backend), func(t *testing.T) {
			root := newRoot(t)
			kr := &spyKeyring{}
			store, sel, err := credentialbackend.ResolveAndOpen(ctx, root, credentialbackend.Mode(backend), backendConfig(kr))
			if err != nil || sel.Backend != backend {
				t.Fatalf("ResolveAndOpen: %v %v", sel, err)
			}
			_ = store.Close()
			before := len(kr.calls())
			kr.fail = true

			if ok, err := HasRegistration(root); ok || err != nil {
				t.Fatalf("no registrations: %v %v", ok, err)
			}
			if st, err := InspectStatus(root); err != nil || st != (Status{State: StateNotEnrolled}) {
				t.Fatalf("no registrations status: %+v %v", st, err)
			}

			h := openRoot(t, root)
			regs := testRegistrations()
			check := func(want EnrollmentState) {
				t.Helper()
				if err := writeRegistrations(h, regs); err != nil {
					t.Fatal(err)
				}
				if ok, err := HasRegistration(root); !ok || err != nil {
					t.Fatalf("HasRegistration: %v %v", ok, err)
				}
				st, err := InspectStatus(root)
				reg, _ := regs.active()
				wantSt := Status{State: want, ClientID: reg.ClientID, Email: reg.Email, Backend: backend, UpdatedAt: reg.UpdatedAt}
				if want == StateNotEnrolled {
					wantSt = Status{State: want, Backend: backend}
				}
				if err != nil || st != wantSt {
					t.Fatalf("InspectStatus = %+v, %v; want %+v", st, err, wantSt)
				}
			}
			check(StateActive)
			r := regs.Registrations["oaiapp_one"]
			r.PlanUsageEnabled = false
			regs.Registrations["oaiapp_one"] = r
			check(StatePlanUsageDisabled)
			r.SignedOut = true
			regs.Registrations["oaiapp_one"] = r
			check(StateSignedOut)
			regs.ActiveClientID = ""
			check(StateNotEnrolled)

			if after := len(kr.calls()); after != before {
				t.Fatalf("passive inspection made %d keyring calls", after-before)
			}
		})
	}

	t.Run("no marker", func(t *testing.T) {
		root := newRoot(t)
		if err := writeRegistrations(openRoot(t, root), testRegistrations()); err != nil {
			t.Fatal(err)
		}
		if st, err := InspectStatus(root); err != nil || st.State != StateActive || st.Backend != "" {
			t.Fatalf("%+v %v", st, err)
		}
	})
	t.Run("bad marker", func(t *testing.T) {
		root := newRoot(t)
		if err := writeRegistrations(openRoot(t, root), testRegistrations()); err != nil {
			t.Fatal(err)
		}
		writeRaw(t, filepath.Join(root, backendConfig(nil).MarkerFile), `{"version":1,"backend":"cloud"}`, 0600)
		if _, err := InspectStatus(root); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("corrupt registrations", func(t *testing.T) {
		root := newRoot(t)
		_ = openRoot(t, root)
		writeRaw(t, filepath.Join(root, registrationsFile), `{`, 0600)
		if _, err := HasRegistration(root); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("HasRegistration err = %v", err)
		}
		if _, err := InspectStatus(root); !errors.Is(err, ErrStateInvalid) {
			t.Fatalf("InspectStatus err = %v", err)
		}
	})
}

const (
	secretAccess  = "sk-access-SECRET-aaaa"
	secretRefresh = "rt-refresh-SECRET-bbbb"
	secretID      = "eyJ-id-SECRET-cccc"
)

func testBundle() TokenBundle {
	return TokenBundle{
		accessToken: secretAccess, refreshToken: secretRefresh, idToken: secretID, tokenType: "Bearer",
		expiresAt: testTime.Add(time.Hour), earliestRefreshAt: testTime.Add(30 * time.Minute),
		scopes: append([]string(nil), DefaultScopes...), savedAt: testTime,
	}
}

func TestTokenBundleRedaction(t *testing.T) {
	b := testBundle()
	type wrapper struct {
		Bundle TokenBundle
		Ptr    *TokenBundle
	}
	var outputs []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		outputs = append(outputs, fmt.Sprintf(verb, b), fmt.Sprintf(verb, &b), fmt.Sprintf(verb, wrapper{b, &b}))
	}
	for _, newHandler := range []func(*bytes.Buffer) slog.Handler{
		func(w *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(w, nil) },
		func(w *bytes.Buffer) slog.Handler { return slog.NewTextHandler(w, nil) },
	} {
		var buf bytes.Buffer
		slog.New(newHandler(&buf)).Info("bundle", "bundle", b, "ptr", &b)
		outputs = append(outputs, buf.String())
	}
	for _, out := range outputs {
		if !strings.Contains(out, "[REDACTED]") {
			t.Errorf("missing [REDACTED]: %s", out)
		}
		for _, secret := range []string{secretAccess, secretRefresh, secretID, "SECRET", "access_token", "refresh_token", "id_token"} {
			if strings.Contains(out, secret) {
				t.Errorf("output leaks %q: %s", secret, out)
			}
		}
	}
	if !b.HasAccessToken() || !b.HasRefreshToken() || !b.HasIDToken() || !b.ExpiresAt().Equal(testTime.Add(time.Hour)) {
		t.Fatal("accessors")
	}
	scopes := b.Scopes()
	scopes[0] = "mutated"
	if b.Scopes()[0] != "openid" {
		t.Fatal("Scopes must return a copy")
	}
}

func TestTokenBundleEncoding(t *testing.T) {
	b := testBundle()
	data, err := encodeTokenBundle(b)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeTokenBundle(data)
	if err != nil || !reflect.DeepEqual(got, b) {
		t.Fatalf("round trip = %+v (%v)", got, err)
	}
	noEarliest := testBundle()
	noEarliest.earliestRefreshAt = time.Time{}
	data, _ = encodeTokenBundle(noEarliest)
	if bytes.Contains(data, []byte("earliest_refresh_at")) {
		t.Fatalf("zero earliest_refresh_at encoded: %s", data)
	}
	if got, err := decodeTokenBundle(data); err != nil || !got.EarliestRefreshAt().IsZero() {
		t.Fatalf("decode without earliest: %v", err)
	}

	for name, mutate := range map[string]func(*TokenBundle){
		"no access":  func(b *TokenBundle) { b.accessToken = "" },
		"no refresh": func(b *TokenBundle) { b.refreshToken = "" },
		"no id":      func(b *TokenBundle) { b.idToken = "" },
		"type":       func(b *TokenBundle) { b.tokenType = "MAC" },
		"expiry":     func(b *TokenBundle) { b.expiresAt = time.Time{} },
		"saved":      func(b *TokenBundle) { b.savedAt = time.Time{} },
		"scope":      func(b *TokenBundle) { b.scopes = []string{"a b"} },
	} {
		bad := testBundle()
		mutate(&bad)
		if _, err := encodeTokenBundle(bad); !errors.Is(err, ErrStateInvalid) {
			t.Errorf("%s: encode err = %v", name, err)
		}
	}
	good, _ := encodeTokenBundle(b)
	for name, data := range map[string]string{
		"duplicate": strings.Replace(string(good), `"version":1`, `"version":1,"version":1`, 1),
		"unknown":   strings.Replace(string(good), `"version":1`, `"version":1,"x":1`, 1),
		"version":   strings.Replace(string(good), `"version":1`, `"version":2`, 1),
		"trailing":  string(good) + "{}",
		"missing":   `{"version":1}`,
	} {
		if _, err := decodeTokenBundle([]byte(data)); !errors.Is(err, ErrStateInvalid) {
			t.Errorf("%s: decode err = %v", name, err)
		}
	}
}

func TestTokenBundleCustodyRoundTrip(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []credentialbackend.Mode{credentialbackend.ModeKeyring, credentialbackend.ModeFile} {
		t.Run(string(mode), func(t *testing.T) {
			root := newRoot(t)
			kr := &spyKeyring{fail: mode == credentialbackend.ModeFile}
			cfg := backendConfig(kr)
			store, sel, err := credentialbackend.ResolveAndOpen(ctx, root, mode, cfg)
			if err != nil || string(sel.Backend) != string(mode) {
				t.Fatalf("ResolveAndOpen: %+v %v", sel, err)
			}
			defer func() { _ = store.Close() }()
			key := []byte("oaiapp_one")
			data, err := encodeTokenBundle(testBundle())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Put(ctx, key, data, nil); err != nil {
				t.Fatal(err)
			}
			rec, err := store.Get(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeTokenBundle(rec.Value)
			if err != nil || !reflect.DeepEqual(got, testBundle()) {
				t.Fatalf("custody round trip: %v", err)
			}

			_, plainErr := os.Stat(filepath.Join(root, cfg.PlainDir))
			calls := kr.calls()
			if mode == credentialbackend.ModeFile {
				if plainErr != nil {
					t.Fatalf("chatgpt-plaintext not used: %v", plainErr)
				}
				if len(calls) != 0 {
					t.Fatalf("file mode touched keyring: %v", calls)
				}
				return
			}
			if !errors.Is(plainErr, os.ErrNotExist) {
				t.Fatalf("keyring mode created plaintext dir: %v", plainErr)
			}
			if len(calls) == 0 {
				t.Fatal("keyring mode made no keyring calls")
			}
			for _, account := range calls {
				if !strings.HasPrefix(account, cfg.KeyringAccountPrefix+"/root-") {
					t.Fatalf("queried non-root-scoped (legacy) account %q", account)
				}
			}
		})
	}
}

func TestStoreLockSerializesAndHonorsCancellation(t *testing.T) {
	ctx := context.Background()
	root := newRoot(t)

	var inside, maxInside, total atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			err := withStoreLock(ctx, root, true, func(string, *os.Root) error {
				n := inside.Add(1)
				for {
					m := maxInside.Load()
					if n <= m || maxInside.CompareAndSwap(m, n) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				inside.Add(-1)
				total.Add(1)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if maxInside.Load() != 1 || total.Load() != 8 {
		t.Fatalf("max concurrent holders %d, total %d", maxInside.Load(), total.Load())
	}

	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- withStoreLock(ctx, root, false, func(string, *os.Root) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	waitCtx, cancel := context.WithCancel(ctx)
	waitErr := make(chan error, 1)
	ran := atomic.Bool{}
	go func() {
		waitErr <- withStoreLock(waitCtx, root, false, func(string, *os.Root) error { ran.Store(true); return nil })
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-waitErr:
		if !errors.Is(err, context.Canceled) || ran.Load() {
			t.Fatalf("waiter err = %v, ran = %v", err, ran.Load())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not unblock the waiter")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := withStoreLock(ctx, root, false, func(string, *os.Root) error { return nil }); err != nil {
		t.Fatalf("lock not released: %v", err)
	}
}
