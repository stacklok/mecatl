package credentialbackend

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
	"github.com/zalando/go-keyring"

	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

// KeyProvider supplies exactly 32 bytes of encryption material. It must never persist keys beside credentials.
type KeyProvider interface {
	StoreKey(context.Context) ([]byte, error)
}

// ExistingKeyProvider supplies an already-created store key without creating one.
// Destructive and read-only operations use this so an idempotent logout cannot
// create new keyring state.
type ExistingKeyProvider interface {
	ExistingStoreKey(context.Context) ([]byte, error)
}

type osKeyring struct{}

func (osKeyring) Get(service, account string) (string, error) {
	return keyring.Get(service, account)
}
func (osKeyring) Set(service, account, value string) error {
	return keyring.Set(service, account, value)
}

func (c Config) keyring() Keyring {
	if c.Keyring == nil {
		return osKeyring{}
	}
	return c.Keyring
}

// KeyringProvider stores one root-scoped encryption key in the OS credential manager.
type KeyringProvider struct {
	root    string
	account string
	lock    *flock.Flock
	cfg     Config
	keyring Keyring
	// existingOnly is used by discovery/connect paths. It forbids all local
	// initialization, including lock-file creation and legacy-key migration.
	existingOnly bool
}

// NewExistingKeyringProvider binds to keyring state that is already present.
// It never creates the store root or its lock, and never migrates legacy state.
func NewExistingKeyringProvider(root string, cfg Config) (*KeyringProvider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !CleanAbs(root) {
		return nil, fmt.Errorf("%s: existing store root is invalid", cfg.ErrorPrefix)
	}
	// #nosec G703 -- root is the caller-selected absolute storage authority, validated above and canonicalized below, not a credential-derived relative path.
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("%s: existing store root: %w", cfg.ErrorPrefix, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s: existing store root is not a directory", cfg.ErrorPrefix)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("%s: canonicalize store root: %w", cfg.ErrorPrefix, err)
	}
	canonical = filepath.Clean(canonical)
	return &KeyringProvider{root: canonical, account: keyringAccountFor(canonical, cfg), cfg: cfg, keyring: cfg.keyring(), existingOnly: true}, nil
}

// keyringAccountFor derives the root-scoped keyring account name; both
// constructors share it so providers for one canonical root always agree.
func keyringAccountFor(canonicalRoot string, cfg Config) string {
	sum := sha256.Sum256(append([]byte(cfg.KeyringAccountDomain), []byte(canonicalRoot)...))
	return cfg.KeyringAccountPrefix + "/root-" + hex.EncodeToString(sum[:])
}

// NewKeyringProvider binds an OS-keyring provider to one absolute, clean store root.
func NewKeyringProvider(root string, cfg Config) (*KeyringProvider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !CleanAbs(root) {
		return nil, fmt.Errorf("%s: store root must be absolute and clean", cfg.ErrorPrefix)
	}
	// #nosec G703 -- root was validated as an absolute, clean trusted adapter boundary above.
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, fmt.Errorf("%s: create store root: %w", cfg.ErrorPrefix, err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("%s: canonicalize store root: %w", cfg.ErrorPrefix, err)
	}
	root = filepath.Clean(root)
	// #nosec G302 G703 -- Intentionally set the caller-selected, symlink-resolved credential storage root to owner-only mode; credential identities do not select this path.
	if err := os.Chmod(root, 0700); err != nil {
		return nil, fmt.Errorf("%s: protect store root: %w", cfg.ErrorPrefix, err)
	}
	return &KeyringProvider{
		root: root, account: keyringAccountFor(root, cfg), cfg: cfg, keyring: cfg.keyring(),
		lock: flock.New(filepath.Join(root, cfg.LockFile), flock.SetPermissions(0600)),
	}, nil
}

func (p *KeyringProvider) storeRoot() string {
	if p == nil {
		return ""
	}
	return p.root
}

func (p *KeyringProvider) keyErr(format string, args ...any) error {
	return fmt.Errorf("%s: %w"+format, append([]any{p.cfg.ErrorPrefix, ErrKeyUnavailable}, args...)...)
}

// ExistingStoreKey returns or migrates an existing key without generating one.
func (p *KeyringProvider) ExistingStoreKey(ctx context.Context) ([]byte, error) {
	if p != nil && p.existingOnly {
		if err := ctx.Err(); err != nil {
			return nil, p.keyErr(": %w", err)
		}
		if key, found, err := p.readKey(p.account); err != nil {
			return nil, err
		} else if found {
			return key, nil
		}
		// Legacy state is readable, but discovery must not migrate it by writing
		// a new root-scoped key.
		if p.cfg.LegacyKeyringAccount != "" {
			if key, found, err := p.readKey(p.cfg.LegacyKeyringAccount); err != nil {
				return nil, err
			} else if found && p.legacyCredentialExists() {
				return key, nil
			}
		}
		return nil, fmt.Errorf("%s: %w", p.cfg.ErrorPrefix, ErrKeyNotFound)
	}
	return p.withLock(ctx, false)
}

// StoreKey returns the key used to protect the credential store, creating it if absent.
func (p *KeyringProvider) StoreKey(ctx context.Context) ([]byte, error) {
	return p.withLock(ctx, true)
}

func (p *KeyringProvider) withLock(ctx context.Context, create bool) ([]byte, error) {
	if p == nil || p.lock == nil || p.keyring == nil {
		return nil, ErrKeyUnavailable
	}
	locked, err := p.lock.TryLockContext(ctx, lockRetry)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, p.keyErr(": acquiring root key lock: %w", ctxErr)
		}
		return nil, p.keyErr(": acquiring root key lock: %w", err)
	}
	if !locked {
		return nil, p.keyErr(": root key lock was not acquired")
	}
	defer func() { _ = p.lock.Unlock() }()
	return p.storeKeyLocked(ctx, create)
}

// storeKeyLocked requires the caller to hold cfg.LockFile. Acquiring it again
// through another descriptor would self-deadlock.
func (p *KeyringProvider) storeKeyLocked(ctx context.Context, create bool) ([]byte, error) {
	// SetPermissions applies on creation; chmod also repairs a pre-existing lock
	// from an older client before any keyring state is inspected.
	if err := os.Chmod(filepath.Join(p.root, p.cfg.LockFile), 0600); err != nil {
		return nil, p.keyErr(": protect root key lock: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, p.keyErr(": %w", err)
	}

	rootKey, found, err := p.readKey(p.account)
	if err != nil {
		// A present but malformed root key is authoritative and must fail closed.
		return nil, err
	}
	if found {
		return rootKey, nil
	}

	if p.cfg.LegacyKeyringAccount != "" && p.legacyCredentialExists() {
		legacyKey, legacyFound, legacyErr := p.readKey(p.cfg.LegacyKeyringAccount)
		if legacyErr == nil && legacyFound {
			if err := p.writeKey(p.account, legacyKey); err != nil {
				clear(legacyKey)
				return nil, err
			}
			return legacyKey, nil
		}
		if legacyErr != nil {
			return nil, legacyErr
		}
	}
	if !create {
		return nil, fmt.Errorf("%s: %w", p.cfg.ErrorPrefix, ErrKeyNotFound)
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, p.keyErr(": generating a key failed: %w", err)
	}
	if err := p.writeKey(p.account, key); err != nil {
		clear(key)
		return nil, err
	}
	return key, nil
}

func (p *KeyringProvider) legacyCredentialExists() bool {
	// An empty namespace can be left by merely opening a store and is not
	// evidence that this root used the legacy global key.
	entries, err := os.ReadDir(filepath.Join(p.root, credentialstore.NamespacePhysicalName(p.cfg.Namespace)))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && strings.HasPrefix(name, "rec-v1-") && strings.HasSuffix(name, ".cred") {
			return true
		}
	}
	return false
}

var errCorruptKeyringValue = errors.New("corrupt keyring value")

func (p *KeyringProvider) readKey(account string) ([]byte, bool, error) {
	value, err := p.keyring.Get(p.cfg.KeyringService, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, p.keyErr(": reading the OS keyring was refused: %w", err)
	}
	key, err := base64.RawStdEncoding.DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, true, p.keyErr(": %w: stored key is corrupt or the wrong length", errCorruptKeyringValue)
	}
	return key, true, nil
}

func (p *KeyringProvider) writeKey(account string, key []byte) error {
	if err := p.keyring.Set(p.cfg.KeyringService, account, base64.RawStdEncoding.EncodeToString(key)); err != nil {
		return p.keyErr(": writing to the OS keyring was refused: %w", err)
	}
	return nil
}

// OpenStore opens cfg's isolated encrypted credential namespace.
func OpenStore(ctx context.Context, root string, keys KeyProvider, cfg Config) (*credentialstore.EncryptedFileStore, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	root, err := validateStoreRoot(root, keys, cfg)
	if err != nil {
		return nil, err
	}
	key, err := keys.StoreKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", cfg.ErrorPrefix, ErrKeyUnavailable, err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%s: %w", cfg.ErrorPrefix, ErrKeyUnavailable)
	}
	defer clear(key)
	return credentialstore.NewEncryptedFile(root, cfg.Namespace, key)
}

// OpenExistingStore opens the encrypted namespace without generating keyring state.
func OpenExistingStore(ctx context.Context, root string, keys ExistingKeyProvider, cfg Config) (*credentialstore.EncryptedFileStore, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	root, err := validateStoreRoot(root, keys, cfg)
	if err != nil {
		return nil, err
	}
	key, err := keys.ExistingStoreKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", cfg.ErrorPrefix, ErrKeyUnavailable, err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%s: %w", cfg.ErrorPrefix, ErrKeyUnavailable)
	}
	defer clear(key)
	store, err := credentialstore.OpenExistingEncryptedFile(root, cfg.Namespace, key)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: existing credential store: %w", cfg.ErrorPrefix, ErrKeyUnavailable, err)
	}
	return store, nil
}

type rootedKeyProvider interface{ storeRoot() string }

func validateStoreRoot(root string, keys any, cfg Config) (string, error) {
	if !CleanAbs(root) {
		return "", fmt.Errorf("%s: store root must be absolute and clean", cfg.ErrorPrefix)
	}
	if keys == nil {
		return "", fmt.Errorf("%s: %w", cfg.ErrorPrefix, ErrKeyUnavailable)
	}
	canonical := root
	if physical, err := filepath.EvalSymlinks(root); err == nil {
		canonical = filepath.Clean(physical)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%s: canonicalize store root: %w", cfg.ErrorPrefix, err)
	}
	if rooted, ok := keys.(rootedKeyProvider); ok && rooted.storeRoot() != canonical {
		return "", fmt.Errorf("%s: key provider root does not match store root", cfg.ErrorPrefix)
	}
	return canonical, nil
}
