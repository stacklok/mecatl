//go:build linux || darwin

package credentialbackend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHeadlessCredentialStorage_Scenario1_LinuxAutoSelection(t *testing.T) {
	cfg := testConfig(nil)
	for _, state := range []secretServiceState{secretServicePresent, secretServiceAbsent, 0} {
		for _, platform := range []string{"linux", "darwin"} {
			calls := 0
			backend, err := chooseFreshBackend(t.Context(), ModeAuto, platform, func(context.Context) (secretServiceState, error) { calls++; return state, nil }, cfg)
			if platform == "darwin" {
				if calls != 0 || backend != BackendKeyring || err != nil {
					t.Fatal("macOS probed")
				}
				continue
			}
			if calls != 1 {
				t.Fatal("Linux did not detect")
			}
			switch state {
			case secretServicePresent:
				if err != nil || backend != BackendKeyring {
					t.Fatal("present misrouted")
				}
			case secretServiceAbsent:
				if err != nil || backend != BackendFile {
					t.Fatal("absent misrouted")
				}
			default:
				if !errors.Is(err, ErrSecretServiceDetection) {
					t.Fatal("unknown state accepted")
				}
			}
		}
	}
	failure := errors.New("detection failure")
	if _, err := chooseFreshBackend(t.Context(), ModeAuto, "linux", func(context.Context) (secretServiceState, error) { return 0, failure }, cfg); !errors.Is(err, failure) {
		t.Fatal("failure downgraded")
	}
	_, err := chooseFreshBackend(t.Context(), ModeAuto, "linux", func(context.Context) (secretServiceState, error) { return 0, ErrSecretServiceDetection }, cfg)
	if !errors.Is(err, ErrSecretServiceDetection) || err.Error() != "clientauth: Secret Service detection failed; choose --credential-store explicitly" {
		t.Fatalf("detection error = %v", err)
	}
	for _, mode := range []Mode{ModeFile, ModeKeyring} {
		_, err := chooseFreshBackend(t.Context(), mode, "linux", func(context.Context) (secretServiceState, error) {
			t.Fatal("explicit selector detected")
			return 0, nil
		}, cfg)
		if err != nil {
			t.Fatal(err)
		}
	}
}

type backendOwnerInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i backendOwnerInfo) Sys() any { return &i.stat }

func TestBackendMetadataRejectsForeignOwner(t *testing.T) {
	cfg := testConfig(nil)
	root := filepath.Join(t.TempDir(), "root")
	if _, err := Resolve(t.Context(), root, ModeFile, cfg); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root, filepath.Join(root, cfg.MarkerFile)} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !privateBackendInfo(info, info.IsDir()) {
			t.Fatal("fixture not admitted")
		}
		stat := *info.Sys().(*syscall.Stat_t)
		stat.Uid++
		if privateBackendInfo(backendOwnerInfo{info, stat}, info.IsDir()) {
			t.Fatal("foreign owner admitted")
		}
	}
}

// withHelperUnregistered proves a path never reaches Secret Service detection:
// an unregistered binary fails detection closed instead of spawning.
func withHelperUnregistered(t *testing.T) {
	t.Helper()
	helperRegistered.Store(false)
	t.Cleanup(func() { helperRegistered.Store(true) })
}

func TestResolveAndOpenHoldsLockOnceWithoutSelfDeadlock(t *testing.T) {
	backend := newMemoryKeyring()
	cfg := chatgptConfig(backend)
	root := filepath.Join(t.TempDir(), "root")
	// A second flock on cfg.LockFile would block until this deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	store, sel, err := ResolveAndOpen(ctx, root, ModeKeyring, cfg)
	if err != nil {
		t.Fatalf("ResolveAndOpen = %v", err)
	}
	if sel.Backend != BackendKeyring || !sel.NewlyPinned {
		t.Fatalf("selection = %#v", sel)
	}
	if _, err := store.Put(ctx, []byte("k"), []byte("v"), nil); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	if backend.setCount != 1 {
		t.Fatalf("keyring writes = %d", backend.setCount)
	}
	data, err := os.ReadFile(filepath.Join(root, cfg.MarkerFile))
	if err != nil || string(data) != `{"version":1,"backend":"keyring"}` {
		t.Fatalf("marker = %q, %v", data, err)
	}
	store, sel, err = ResolveAndOpen(ctx, root, ModeAuto, cfg)
	if err != nil || sel.Backend != BackendKeyring || sel.NewlyPinned {
		t.Fatalf("pinned reopen = %#v, %v", sel, err)
	}
	got, err := store.Get(ctx, []byte("k"))
	_ = store.Close()
	if err != nil || string(got.Value) != "v" {
		t.Fatalf("reopened record = %q, %v", got.Value, err)
	}
	if _, _, err := ResolveAndOpen(ctx, root, ModeFile, cfg); !errors.Is(err, ErrBackendConflict) {
		t.Fatalf("conflicting mode = %v", err)
	}
	// The two-step path shares the same marker, lock, and key.
	two, err := Open(ctx, root, BackendKeyring, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = two.Close()
	if backend.setCount != 1 {
		t.Fatalf("keyring writes after reopen = %d", backend.setCount)
	}
}

func TestResolveAndOpenLockedKeyringWritesNoMarker(t *testing.T) {
	keys := &failingKeyring{}
	cfg := chatgptConfig(keys)
	root := filepath.Join(t.TempDir(), "root")
	_, _, err := ResolveAndOpen(t.Context(), root, ModeKeyring, cfg)
	if !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("locked keyring = %v", err)
	}
	if keys.count() == 0 {
		t.Fatal("keyring boundary not reached")
	}
	if _, err := os.Lstat(filepath.Join(root, cfg.MarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed open wrote marker: %v", err)
	}
	before := keys.count()
	store, sel, err := ResolveAndOpen(t.Context(), root, ModeFile, cfg)
	if err != nil || sel.Backend != BackendFile || !sel.NewlyPinned {
		t.Fatalf("file retry = %#v, %v", sel, err)
	}
	_ = store.Close()
	if keys.count() != before {
		t.Fatal("file retry contacted keyring")
	}
	if info, err := os.Lstat(filepath.Join(root, "chatgpt-plaintext")); err != nil || !info.IsDir() {
		t.Fatalf("plaintext dir: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "clientauth-plaintext")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("default plaintext dir used")
	}
	reopened, backend, err := OpenExisting(t.Context(), root, cfg)
	if err != nil || backend != BackendFile {
		t.Fatalf("existing reopen = %s, %v", backend, err)
	}
	_ = reopened.Close()
}

func TestModeFileMakesNoDetectionOrKeyringCalls(t *testing.T) {
	withHelperUnregistered(t)
	keys := &failingKeyring{}
	cfg := chatgptConfig(keys)
	root := filepath.Join(t.TempDir(), "one")
	store, sel, err := ResolveAndOpen(t.Context(), root, ModeFile, cfg)
	if err != nil || sel.Backend != BackendFile {
		t.Fatalf("ResolveAndOpen(file) = %#v, %v", sel, err)
	}
	_ = store.Close()
	root = filepath.Join(t.TempDir(), "two")
	if sel, err = Resolve(t.Context(), root, ModeFile, cfg); err != nil || sel.Backend != BackendFile {
		t.Fatalf("Resolve(file) = %#v, %v", sel, err)
	}
	opened, err := Open(t.Context(), root, BackendFile, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = opened.Close()
	if keys.count() != 0 {
		t.Fatalf("file mode made %d keyring calls", keys.count())
	}
}

func TestReadPin(t *testing.T) {
	keys := &failingKeyring{}
	cfg := chatgptConfig(keys)
	root := filepath.Join(t.TempDir(), "root")
	_, handle, err := OpenPrivateRoot(root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Close() }()
	if _, err := ReadPin(handle, cfg); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrBackendState) {
		t.Fatalf("missing pin = %v", err)
	}
	if _, err := Resolve(t.Context(), root, ModeFile, cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPin(handle, cfg); err != nil || got != BackendFile {
		t.Fatalf("ReadPin = %q, %v", got, err)
	}
	marker := filepath.Join(root, cfg.MarkerFile)
	for name, data := range map[string]string{
		"corrupt":        `{"version":1,`,
		"version":        `{"version":2,"backend":"file"}`,
		"backend":        `{"version":1,"backend":"cloud"}`,
		"unknown field":  `{"version":1,"backend":"file","extra":true}`,
		"case duplicate": `{"version":1,"backend":"file","Backend":"keyring"}`,
	} {
		if err := os.WriteFile(marker, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPin(handle, cfg); !errors.Is(err, ErrBackendState) || !strings.HasPrefix(err.Error(), "chatgpt: ") {
			t.Errorf("%s: ReadPin = %v", name, err)
		}
	}
	if err := os.Chmod(marker, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPin(handle, cfg); !errors.Is(err, ErrBackendState) {
		t.Fatalf("world-readable pin = %v", err)
	}
	if keys.count() != 0 {
		t.Fatalf("ReadPin or file-mode Resolve made %d keyring calls", keys.count())
	}
}

func TestDecodeStrictJSONRejectsCaseFoldedDuplicateKeys(t *testing.T) {
	var out struct {
		Version int `json:"version"`
	}
	for _, data := range []string{`{"version":1,"Version":2}`, `{"VERSION":1,"version":2}`, `{"version":1,"version":1}`} {
		if err := DecodeStrictJSON([]byte(data), &out); !errors.Is(err, ErrBackendState) {
			t.Errorf("%s: err = %v", data, err)
		}
	}
	if err := DecodeStrictJSON([]byte(`{"version":3}`), &out); err != nil || out.Version != 3 {
		t.Fatalf("valid = %d, %v", out.Version, err)
	}
}

func TestWithRootLockAndWritePrivateFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	noop := func(string, *os.Root) error { return nil }
	if err := WithRootLock(t.Context(), root, false, ".lock", noop); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing root = %v", err)
	}
	for _, bad := range []string{"", ".", "../x", "a/b"} {
		if err := WithRootLock(t.Context(), root, true, bad, noop); !errors.Is(err, ErrBackendState) {
			t.Fatalf("lock file %q = %v", bad, err)
		}
	}
	err := WithRootLock(t.Context(), root, true, ".lock", func(canonical string, handle *os.Root) error {
		if want, _ := filepath.EvalSymlinks(root); canonical != want {
			t.Errorf("canonical = %q, want %q", canonical, want)
		}
		return WritePrivateFile(handle, "state.json", ".state-*.tmp", []byte(`{}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(root, "state.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("state.json = %v, %v", info, err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(root, ".state-*")); len(leftovers) != 0 {
		t.Fatalf("temp files left: %v", leftovers)
	}
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenPrivateRoot(root, false); !errors.Is(err, ErrBackendState) {
		t.Fatalf("0755 root = %v", err)
	}
}

func TestResolveAndOpenHonorsHeldLockDeadline(t *testing.T) {
	cfg := chatgptConfig(newMemoryKeyring())
	root := filepath.Join(t.TempDir(), "root")
	if _, err := Resolve(t.Context(), root, ModeFile, cfg); err != nil {
		t.Fatal(err)
	}
	holder, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.lock.Unlock() }()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := ResolveAndOpen(ctx, root, ModeFile, cfg); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended ResolveAndOpen = %v", err)
	}
}
