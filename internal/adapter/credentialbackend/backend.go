//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package credentialbackend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"

	"github.com/gofrs/flock"

	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

func (c Config) stateErr() error { return fmt.Errorf("%s: %w", c.ErrorPrefix, ErrBackendState) }

// Resolve selects and pins a backend before interactive OAuth. It releases
// cfg.LockFile before returning; Open then opens the pinned store.
func Resolve(ctx context.Context, root string, requested Mode, cfg Config) (Selection, error) {
	if err := cfg.Validate(); err != nil {
		return Selection{}, err
	}
	return resolve(ctx, root, requested, true, cfg)
}

// Open opens the selected creating store, never choosing a backend.
func Open(ctx context.Context, root string, backend Backend, cfg Config) (credentialstore.Store, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !validBackend(backend) {
		return nil, cfg.stateErr()
	}
	selection, err := resolve(ctx, root, Mode(backend), false, cfg)
	if err != nil {
		return nil, err
	}
	return openSelected(ctx, root, selection.Backend, false, cfg)
}

// OpenExisting uses the existing pin, or pins valid legacy evidence.
func OpenExisting(ctx context.Context, root string, cfg Config) (credentialstore.Store, Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, "", err
	}
	selection, err := resolve(ctx, root, ModeAuto, false, cfg)
	if err != nil {
		return nil, "", err
	}
	store, err := openSelected(ctx, root, selection.Backend, true, cfg)
	return store, selection.Backend, err
}

// ResolveAndOpen selects a backend and opens its creating store under one
// hold of cfg.LockFile. A fresh pin is written only after the store opens, so
// a failed keyring open leaves the root unpinned and a retry may choose file.
func ResolveAndOpen(ctx context.Context, root string, requested Mode, cfg Config) (credentialstore.Store, Selection, error) {
	if err := cfg.Validate(); err != nil {
		return nil, Selection{}, err
	}
	if err := validMode(requested, cfg); err != nil {
		return nil, Selection{}, err
	}
	root, handle, unlock, err := lockRoot(ctx, root, true, cfg.LockFile, cfg)
	if err != nil {
		return nil, Selection{}, err
	}
	defer unlock()
	selection, err := selectLocked(ctx, handle, root, requested, true, cfg)
	if err != nil {
		return nil, Selection{}, err
	}
	var store credentialstore.Store
	if selection.Backend == BackendFile {
		store, err = openPlain(root, false, cfg)
	} else {
		var keys *KeyringProvider
		if keys, err = NewKeyringProvider(root, cfg); err == nil {
			store, err = openEncrypted(OpenStore(ctx, root, lockedKeys{keys}, cfg))
		}
	}
	if err != nil {
		return nil, Selection{}, err
	}
	if selection.NewlyPinned {
		if err := writePin(ctx, handle, selection.Backend, cfg); err != nil {
			_ = store.Close()
			return nil, Selection{}, err
		}
	}
	return store, selection, nil
}

// lockedKeys reads the key while ResolveAndOpen already holds cfg.LockFile.
type lockedKeys struct{ *KeyringProvider }

func (k lockedKeys) StoreKey(ctx context.Context) ([]byte, error) {
	return k.storeKeyLocked(ctx, true)
}

func validMode(requested Mode, cfg Config) error {
	if requested != ModeAuto && requested != ModeKeyring && requested != ModeFile {
		return fmt.Errorf("%s: credential-store must be auto, keyring, or file", cfg.ErrorPrefix)
	}
	return nil
}

func resolve(ctx context.Context, root string, requested Mode, create bool, cfg Config) (Selection, error) {
	if err := validMode(requested, cfg); err != nil {
		return Selection{}, err
	}
	root, handle, unlock, err := lockRoot(ctx, root, create, cfg.LockFile, cfg)
	if err != nil {
		return Selection{}, err
	}
	defer unlock()
	selection, err := selectLocked(ctx, handle, root, requested, create, cfg)
	if err != nil || !selection.NewlyPinned {
		return selection, err
	}
	if err := writePin(ctx, handle, selection.Backend, cfg); err != nil {
		return Selection{}, err
	}
	return selection, nil
}

// sharedConfig carries the error prefix for the exported, adapter-neutral
// helpers.
var sharedConfig = Config{ErrorPrefix: "credentialbackend"}

// WithRootLock runs fn while holding root/lockFile. It opens root as
// OpenPrivateRoot does, then creates or validates lockFile as an owner-only,
// single-link regular file and flocks it; waiting stops when ctx ends. A
// missing root without create matches os.ErrNotExist; other root and lock
// failures wrap ErrBackendState.
func WithRootLock(ctx context.Context, root string, create bool, lockFile string, fn func(canonicalRoot string, rootHandle *os.Root) error) error {
	if !singleFileName(lockFile) {
		return sharedConfig.stateErr()
	}
	canonical, handle, unlock, err := lockRoot(ctx, root, create, lockFile, sharedConfig)
	if err != nil {
		return err
	}
	defer unlock()
	return fn(canonical, handle)
}

// lockRoot validates root and holds lockFile until unlock is called.
func lockRoot(ctx context.Context, root string, create bool, lockFile string, cfg Config) (string, *os.Root, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, nil, err
	}
	root, handle, err := openPrivateRoot(root, create, cfg)
	if err != nil {
		return "", nil, nil, err
	}
	lock, err := lockPrivateFile(ctx, root, handle, lockFile, cfg)
	if err != nil {
		_ = handle.Close()
		return "", nil, nil, err
	}
	return root, handle, func() { _ = lock.Close(); _ = handle.Close() }, nil
}

// lockPrivateFile creates or validates canonical/name inside handle and
// flocks it, verifying the path-opened lock is the validated rooted file.
func lockPrivateFile(ctx context.Context, canonical string, handle *os.Root, name string, cfg Config) (*flock.Flock, error) {
	// Share an existing lock file, validating rather than repairing it.
	lockFile, err := handle.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = lockFile.Close()
	} else if errors.Is(err, os.ErrExist) {
		err = nil
	}
	if err != nil {
		return nil, cfg.stateErr()
	}
	if _, err := privateBackendFile(handle, name, cfg); err != nil {
		return nil, cfg.stateErr()
	}
	lock := flock.New(filepath.Join(canonical, name), flock.SetPermissions(0600))
	locked, err := lock.TryLockContext(ctx, lockRetry)
	if err != nil || !locked {
		_ = lock.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, cfg.stateErr()
	}
	lockedInfo, err := lock.Stat()
	if err != nil {
		_ = lock.Close()
		return nil, cfg.stateErr()
	}
	rootedInfo, err := privateBackendFile(handle, name, cfg)
	if err != nil || !os.SameFile(lockedInfo, rootedInfo) {
		_ = lock.Close()
		return nil, cfg.stateErr()
	}
	return lock, nil
}

// pinFile is the cfg.MarkerFile document.
type pinFile struct {
	Version int     `json:"version"`
	Backend Backend `json:"backend"`
}

// ReadPin passively reads root's backend pin: no lock, keyring, or D-Bus. A
// missing marker matches os.ErrNotExist; a corrupt, invalid, or unsafe one
// wraps ErrBackendState.
func ReadPin(root *os.Root, cfg Config) (Backend, error) {
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	data, err := readPrivateFile(root, cfg.MarkerFile, cfg)
	if err != nil {
		return "", err
	}
	var pin pinFile
	if strictJSON(data, &pin, cfg) != nil || pin.Version != 1 || !validBackend(pin.Backend) {
		return "", cfg.stateErr()
	}
	return pin.Backend, nil
}

// selectLocked reads the pin or chooses a fresh backend; NewlyPinned reports
// that the caller must still write the pin.
func selectLocked(ctx context.Context, handle *os.Root, root string, requested Mode, create bool, cfg Config) (Selection, error) {
	pinned, err := ReadPin(handle, cfg)
	if err == nil {
		if requested != ModeAuto && string(requested) != string(pinned) {
			return Selection{}, fmt.Errorf("%s: %w", cfg.ErrorPrefix, ErrBackendConflict)
		}
		return Selection{Backend: pinned}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Selection{}, err
	}
	legacy := false
	if cfg.LegacyEvidence != nil {
		if legacy, err = cfg.LegacyEvidence(handle, root); err != nil {
			return Selection{}, err
		}
	}
	if !create && !legacy {
		return Selection{}, credentialstore.ErrNotFound
	}
	backend := BackendKeyring
	if !legacy {
		backend, err = chooseFreshBackend(ctx, requested, runtime.GOOS, detectLinuxSecretService, cfg)
		if err != nil {
			return Selection{}, err
		}
	}
	if requested != ModeAuto && string(requested) != string(backend) {
		return Selection{}, fmt.Errorf("%s: %w: legacy keyring enrollment", cfg.ErrorPrefix, ErrBackendConflict)
	}
	return Selection{Backend: backend, NewlyPinned: true}, nil
}

func writePin(ctx context.Context, handle *os.Root, backend Backend, cfg Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, _ := json.Marshal(pinFile{Version: 1, Backend: backend})
	return writeMarker(handle, data, cfg)
}

func chooseFreshBackend(ctx context.Context, requested Mode, platform string, detect func(context.Context) (secretServiceState, error), cfg Config) (Backend, error) {
	if requested == ModeFile {
		return BackendFile, nil
	}
	if requested == ModeAuto && platform == "linux" {
		state, err := detect(ctx)
		if errors.Is(err, ErrSecretServiceDetection) {
			return "", fmt.Errorf("%s: %w", cfg.ErrorPrefix, err)
		}
		if err != nil {
			return "", err
		}
		switch state {
		case secretServiceAbsent:
			return BackendFile, nil
		case secretServicePresent:
			return BackendKeyring, nil
		default:
			return "", fmt.Errorf("%s: %w", cfg.ErrorPrefix, ErrSecretServiceDetection)
		}
	}
	return BackendKeyring, nil
}

func validBackend(backend Backend) bool {
	return backend == BackendKeyring || backend == BackendFile
}

func openSelected(ctx context.Context, root string, backend Backend, existing bool, cfg Config) (credentialstore.Store, error) {
	if backend == BackendFile {
		return openPlain(root, existing, cfg)
	}
	if existing {
		keys, err := NewExistingKeyringProvider(root, cfg)
		if err != nil {
			return nil, err
		}
		return openEncrypted(OpenExistingStore(ctx, root, keys, cfg))
	}
	keys, err := NewKeyringProvider(root, cfg)
	if err != nil {
		return nil, err
	}
	return openEncrypted(OpenStore(ctx, root, keys, cfg))
}

// openEncrypted avoids returning a typed nil store as a non-nil interface.
func openEncrypted(store *credentialstore.EncryptedFileStore, err error) (credentialstore.Store, error) {
	if err != nil {
		return nil, err
	}
	return store, nil
}

func openPlain(root string, existing bool, cfg Config) (credentialstore.Store, error) {
	var store *credentialstore.PlainFileStore
	var err error
	if existing {
		store, err = credentialstore.OpenExistingPlainFileInDir(root, cfg.plainDir(), cfg.Namespace)
	} else {
		store, err = credentialstore.NewPlainFileInDir(root, cfg.plainDir(), cfg.Namespace)
	}
	if err != nil {
		return nil, err
	}
	return store, nil
}

// OpenPrivateRoot validates root (CleanAbs, an owner-only 0700 directory that
// is not itself a symlink), creating it 0700 when create is set, and opens its
// canonical path, re-checking that the opened directory is the validated one.
// A missing root without create matches os.ErrNotExist; other failures wrap
// ErrBackendState.
func OpenPrivateRoot(root string, create bool) (string, *os.Root, error) {
	return openPrivateRoot(root, create, sharedConfig)
}

func openPrivateRoot(root string, create bool, cfg Config) (string, *os.Root, error) {
	if !CleanAbs(root) {
		return "", nil, cfg.stateErr()
	}
	// #nosec G703 -- root is the explicitly supplied storage authority, not a path relative to another authority; Clean/Abs is checked above, ownership/type/mode below.
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) && create {
		// #nosec G703 -- creation is intentionally at the caller-selected absolute storage root; no client or credential identity contributes path components.
		if err := os.MkdirAll(root, 0700); err != nil {
			return "", nil, cfg.stateErr()
		}
		// #nosec G703 -- validate the newly created authority before admitting it.
		info, err = os.Lstat(root)
	}
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", cfg.stateErr(), err)
	}
	if !privateBackendInfo(info, true) {
		return "", nil, cfg.stateErr()
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil, cfg.stateErr()
	}
	handle, err := os.OpenRoot(canonical)
	if err != nil {
		return "", nil, cfg.stateErr()
	}
	opened, err := handle.Stat(".")
	if err != nil || !privateBackendInfo(opened, true) || !os.SameFile(info, opened) {
		_ = handle.Close()
		return "", nil, cfg.stateErr()
	}
	return canonical, handle, nil
}

func privateBackendInfo(info os.FileInfo, dir bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(stat.Uid) != int64(os.Geteuid()) {
		return false
	}
	if dir {
		return info.IsDir() && info.Mode().Perm() == 0700
	}
	return info.Mode().IsRegular() && info.Mode().Perm() == 0600 && reflect.ValueOf(stat.Nlink).Uint() == 1
}

func privateBackendFile(root *os.Root, name string, cfg Config) (os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, cfg.stateErr()
	}
	if !privateBackendInfo(info, false) {
		return nil, cfg.stateErr()
	}
	return info, nil
}

// ReadPrivateFile reads a bounded, owner-only, single-link regular file in
// root. A missing file returns an error matching os.ErrNotExist; any other
// failure wraps ErrBackendState.
func ReadPrivateFile(root *os.Root, name string) ([]byte, error) {
	return readPrivateFile(root, name, sharedConfig)
}

func readPrivateFile(root *os.Root, name string, cfg Config) ([]byte, error) {
	info, err := privateBackendFile(root, name, cfg)
	if err != nil {
		return nil, err
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, cfg.stateErr()
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !privateBackendInfo(opened, false) || !os.SameFile(info, opened) {
		return nil, cfg.stateErr()
	}
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		return nil, cfg.stateErr()
	}
	return data, nil
}

func writeMarker(root *os.Root, data []byte, cfg Config) error {
	if err := WritePrivateFile(root, cfg.MarkerFile, cfg.TempPrefix, data); err != nil {
		return cfg.stateErr()
	}
	return nil
}

// WritePrivateFile atomically replaces name in root with a 0600 file holding
// data: a confined, exclusively created temp file, fsync, rename, and
// directory fsync. The temp name is tempPrefix with its last "*" (or its end)
// replaced by a random suffix; it is removed on any failure. Failures wrap
// ErrBackendState.
func WritePrivateFile(root *os.Root, name, tempPrefix string, data []byte) error {
	cfg := sharedConfig
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return cfg.stateErr()
	}
	prefix, suffix := tempPrefix, ""
	if i := strings.LastIndex(tempPrefix, "*"); i >= 0 {
		prefix, suffix = tempPrefix[:i], tempPrefix[i+1:]
	}
	temp := prefix + hex.EncodeToString(random[:]) + suffix
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return cfg.stateErr()
	}
	renamed := false
	defer func() {
		_ = f.Close()
		if !renamed {
			_ = root.Remove(temp)
		}
	}()
	// Chmod clears any bits a restrictive umask removed, never adds others.
	if err := f.Chmod(0600); err != nil {
		return cfg.stateErr()
	}
	if _, err := f.Write(data); err != nil {
		return cfg.stateErr()
	}
	if err := f.Sync(); err != nil {
		return cfg.stateErr()
	}
	if err := f.Close(); err != nil {
		return cfg.stateErr()
	}
	if err := root.Rename(temp, name); err != nil {
		return cfg.stateErr()
	}
	renamed = true
	dir, err := root.Open(".")
	if err != nil {
		return cfg.stateErr()
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Sync(); err != nil {
		return cfg.stateErr()
	}
	return nil
}

// DecodeStrictJSON decodes exactly one JSON value into out, rejecting unknown
// fields, trailing data, and duplicate object keys at any depth. Failures wrap
// ErrBackendState.
func DecodeStrictJSON(data []byte, out any) error {
	return strictJSON(data, out, sharedConfig)
}

func strictJSON(data []byte, out any, cfg Config) error {
	// Reject duplicate keys recursively, including those hidden in legacy rows.
	d := json.NewDecoder(bytes.NewReader(data))
	if err := uniqueJSONValue(d); err != nil {
		return cfg.stateErr()
	}
	if _, err := d.Token(); err != io.EOF {
		return cfg.stateErr()
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return cfg.stateErr()
	}
	return nil
}

func uniqueJSONValue(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			folded := strings.ToLower(name)
			if !ok || seen[folded] {
				return ErrBackendState
			}
			seen[folded] = true
		}
		if err := uniqueJSONValue(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}
