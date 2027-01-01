//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package credentialbackend

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

const legacyAccount = "encrypted-store-key/v1"

func TestExistingOnlyStoreDoesNotCreateReplacementState(t *testing.T) {
	cfg := testConfig(newMemoryKeyring())
	root := filepath.Join(t.TempDir(), "missing")
	if _, err := NewExistingKeyringProvider(root, cfg); err == nil {
		t.Fatal("missing keyring root unexpectedly opened")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing keyring root was created: %v", err)
	}

	existing := t.TempDir()
	keys, err := NewExistingKeyringProvider(existing, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys.ExistingStoreKey(t.Context()); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("missing key unexpectedly returned %v", err)
	}
	if _, err := os.Stat(filepath.Join(existing, cfg.LockFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("existing-only key lookup created lock: %v", err)
	}
	if _, err := OpenExistingStore(t.Context(), existing, fakeKeys{key: make([]byte, 32)}, cfg); err == nil {
		t.Fatal("missing credential namespace unexpectedly opened")
	}
	if _, err := os.Stat(filepath.Join(existing, cfg.LockFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("existing-only store open created lock: %v", err)
	}
}

func TestRootScopedKeyringConcurrentOpensConverge(t *testing.T) {
	// Distinct providers own distinct flock handles to the same root-local file.
	// gofrs/flock implements these handles with an OS advisory lock, so this is the
	// same contention path used by separate processes without a subprocess harness.
	root := t.TempDir()
	backend := newMemoryKeyring()
	cfg := testConfig(backend)
	first, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	providers := []*KeyringProvider{first, second}
	keys := make([][]byte, len(providers))
	errs := make([]error, len(providers))
	var wg sync.WaitGroup
	for i := range providers {
		wg.Go(func() {
			store, openErr := OpenStore(t.Context(), root, providers[i], cfg)
			if openErr == nil {
				_ = store.Close()
			}
			errs[i] = openErr
			keys[i], _ = providers[i].ExistingStoreKey(t.Context())
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if string(keys[0]) != string(keys[1]) || backend.setCount != 1 {
		t.Fatalf("keys converged = %v, keyring writes = %d", string(keys[0]) == string(keys[1]), backend.setCount)
	}
}

func TestRootScopedKeyringDomainsAreIndependent(t *testing.T) {
	cfg := testConfig(newMemoryKeyring())
	oneRoot, twoRoot := t.TempDir(), t.TempDir()
	one, err := NewKeyringProvider(oneRoot, cfg)
	if err != nil {
		t.Fatal(err)
	}
	two, err := NewKeyringProvider(twoRoot, cfg)
	if err != nil {
		t.Fatal(err)
	}
	oneKey, err := one.StoreKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	twoKey, err := two.StoreKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if one.account == two.account || string(oneKey) == string(twoKey) {
		t.Fatal("independent roots shared an account or key")
	}
	if strings.Contains(one.account, oneRoot) || strings.Contains(two.account, twoRoot) {
		t.Fatal("keyring account disclosed a raw store path")
	}
}

func TestKeyringAccountsAreDistinctPerConsumer(t *testing.T) {
	root := t.TempDir()
	backend := newMemoryKeyring()
	clientauth, err := NewKeyringProvider(root, testConfig(backend))
	if err != nil {
		t.Fatal(err)
	}
	chatgpt, err := NewKeyringProvider(root, chatgptConfig(backend))
	if err != nil {
		t.Fatal(err)
	}
	if clientauth.account == chatgpt.account {
		t.Fatalf("consumers share keyring account %q for one root", clientauth.account)
	}
	want := "encrypted-store-key/v1/root-"
	if !strings.HasPrefix(clientauth.account, want) || !strings.HasPrefix(chatgpt.account, want) {
		t.Fatalf("accounts = %q, %q", clientauth.account, chatgpt.account)
	}
}

func TestRootScopedKeyringMigratesLegacyAndPreservesCredentials(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	backend := newMemoryKeyring()
	cfg := testConfig(backend)
	legacy := bytesOf(7)
	backend.put(legacyAccount, legacy)

	oldStore, err := credentialstore.NewEncryptedFile(root, cfg.Namespace, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldStore.Put(t.Context(), []byte("legacy-key"), []byte("still-readable"), nil); err != nil {
		t.Fatal(err)
	}
	_ = oldStore.Close()

	provider, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenExistingStore(t.Context(), root, provider, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	record, err := store.Get(t.Context(), []byte("legacy-key"))
	if err != nil || string(record.Value) != "still-readable" {
		t.Fatalf("migrated credential = %q, %v", record.Value, err)
	}
	if _, ok := backend.value(legacyAccount); !ok {
		t.Fatal("legacy keyring entry was removed")
	}
	if got, ok := backend.value(provider.account); !ok || got != base64.RawStdEncoding.EncodeToString(legacy) {
		t.Fatal("root keyring entry was not copied from legacy")
	}
}

func TestEmptyLegacyAccountNeverReadsOrMigratesLegacyKey(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	backend := newMemoryKeyring()
	cfg := testConfig(backend)
	cfg.LegacyKeyringAccount = ""
	legacy := bytesOf(7)
	backend.put(legacyAccount, legacy)
	backend.put("", legacy)
	old, err := credentialstore.NewEncryptedFile(root, cfg.Namespace, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Put(t.Context(), []byte("legacy-key"), []byte("legacy"), nil); err != nil {
		t.Fatal(err)
	}
	_ = old.Close()
	provider, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.ExistingStoreKey(t.Context()); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("legacy key adopted without LegacyKeyringAccount: %v", err)
	}
	existing, err := NewExistingKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := existing.ExistingStoreKey(t.Context()); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("existing-only provider adopted legacy key: %v", err)
	}
	if backend.getCount != 2 || backend.setCount != 0 {
		t.Fatalf("keyring gets=%d sets=%d, want only the two root-account reads", backend.getCount, backend.setCount)
	}
}

func TestRootScopedKeyringRootKeyWinsAndCorruptionFailsClosed(t *testing.T) {
	root := t.TempDir()
	backend := newMemoryKeyring()
	provider, err := NewKeyringProvider(root, testConfig(backend))
	if err != nil {
		t.Fatal(err)
	}
	rootKey, legacy := bytesOf(1), bytesOf(2)
	backend.put(provider.account, rootKey)
	backend.put(legacyAccount, legacy)
	got, err := provider.StoreKey(t.Context())
	if err != nil || string(got) != string(rootKey) {
		t.Fatalf("root key = %x, %v", got, err)
	}
	backend.mu.Lock()
	backend.values[provider.account] = "corrupt"
	backend.mu.Unlock()
	if _, err := provider.StoreKey(t.Context()); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("corrupt root key error = %v", err)
	}
}

func TestRootScopedKeyringExistingOpenCreatesNoKey(t *testing.T) {
	root := t.TempDir()
	backend := newMemoryKeyring()
	cfg := testConfig(backend)
	provider, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExistingStore(t.Context(), root, provider, cfg); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("existing open error = %v", err)
	}
	if backend.setCount != 0 {
		t.Fatalf("existing open wrote %d keyring entries", backend.setCount)
	}
}

func TestExistingEmptyLegacyNamespaceDoesNotMigrateGlobalKey(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	backend := newMemoryKeyring()
	cfg := testConfig(backend)
	legacy := bytesOf(9)
	backend.put(legacyAccount, legacy)
	store, err := credentialstore.NewEncryptedFile(root, cfg.Namespace, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	provider, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExistingStore(t.Context(), root, provider, cfg); !errors.Is(err, ErrKeyUnavailable) {
		t.Fatalf("empty namespace existing open = %v", err)
	}
	if _, ok := backend.value(provider.account); ok {
		t.Fatal("empty legacy namespace created a root-scoped keyring account")
	}
}

func TestReadOnlyLegacyNamespaceWithCredentialMigratesGlobalKey(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	backend := newMemoryKeyring()
	cfg := testConfig(backend)
	legacy := bytesOf(10)
	backend.put(legacyAccount, legacy)
	store, err := credentialstore.NewEncryptedFile(root, cfg.Namespace, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(t.Context(), []byte("read-only-legacy"), []byte("legacy"), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	provider, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Create the lock before making the root read-only; migration only needs to
	// inspect the namespace and copy keyring state.
	lockFile, err := os.OpenFile(filepath.Join(root, cfg.LockFile), os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- test-owned path.
	if err != nil {
		t.Fatal(err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	got, err := provider.ExistingStoreKey(t.Context())
	if err != nil || !bytes.Equal(got, legacy) {
		t.Fatalf("read-only legacy migration = %x, %v", got, err)
	}
	if _, ok := backend.value(provider.account); !ok {
		t.Fatal("read-only legacy migration did not create the root-scoped keyring account")
	}
}

func TestRootScopedKeyringLockHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	cfg := testConfig(newMemoryKeyring())
	holder, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	waiter, err := NewKeyringProvider(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.lock.Unlock() }()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = waiter.StoreKey(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock cancellation error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("lock cancellation took %s", elapsed)
	}
}

func TestKeyErrorsKeepPrefixAndSentinel(t *testing.T) {
	provider, err := NewKeyringProvider(t.TempDir(), testConfig(&failingKeyring{}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.StoreKey(t.Context())
	if !errors.Is(err, ErrKeyUnavailable) || !strings.HasPrefix(err.Error(), "clientauth: encryption key unavailable: reading the OS keyring was refused") {
		t.Fatalf("key error = %v", err)
	}
}
