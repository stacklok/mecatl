// Package credentialbackend selects, pins, and opens a root-scoped credential
// store backed by either the OS keyring (encrypting a local store) or an
// owner-only plaintext file store. Each adapter supplies its own Config so
// their markers, locks, keyring accounts, and plaintext directories stay
// disjoint.
package credentialbackend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Mode is the login-only backend selector.
type Mode string

// Supported login-only selectors.
const (
	ModeAuto    Mode = "auto"
	ModeKeyring Mode = "keyring"
	ModeFile    Mode = "file"
)

// ParseMode validates a credential-store selector ("auto", "keyring", or "file").
func ParseMode(raw string) (Mode, error) {
	switch mode := Mode(raw); mode {
	case ModeAuto, ModeKeyring, ModeFile:
		return mode, nil
	default:
		return "", errors.New("credential-store must be auto, keyring, or file")
	}
}

// Backend is the durable, closed backend vocabulary.
type Backend string

// Supported durable backends.
const (
	BackendKeyring Backend = "keyring"
	BackendFile    Backend = "file"
)

// Selection reports the root's authoritative backend.
type Selection struct {
	Backend     Backend
	NewlyPinned bool
}

// Sentinels are unprefixed; returned errors wrap them behind Config.ErrorPrefix.
var (
	// ErrKeyUnavailable indicates that the credential encryption key is unavailable.
	ErrKeyUnavailable = errors.New("encryption key unavailable")
	// ErrKeyNotFound indicates that no encryption key exists in the OS keyring
	// for the store root (as opposed to a locked or refusing keyring). It wraps
	// ErrKeyUnavailable so existing callers still classify it as a key failure.
	ErrKeyNotFound = fmt.Errorf("%w: not found", ErrKeyUnavailable)
	// ErrBackendState indicates invalid or unsafe backend metadata or storage root.
	ErrBackendState = errors.New("credential backend state is invalid or unsafe")
	// ErrSecretServiceDetection indicates that Linux auto selection could not
	// determine whether Secret Service is present.
	ErrSecretServiceDetection = errors.New("Secret Service detection failed; choose --credential-store explicitly") //nolint:revive,staticcheck // Proper noun; returned errors are always prefixed.
	// ErrBackendConflict indicates a requested backend that differs from the pin.
	ErrBackendConflict = errors.New("credential-store conflicts with the pinned backend")
)

// Keyring is the narrow OS-keyring seam. Get must return keyring.ErrNotFound
// (github.com/zalando/go-keyring) for an absent account.
type Keyring interface {
	Get(service, account string) (string, error)
	Set(service, account, value string) error
}

const (
	defaultPlainDir = "clientauth-plaintext"
	lockRetry       = 10 * time.Millisecond
)

// Config is one adapter's byte-exact backend identity.
type Config struct {
	// ErrorPrefix prefixes returned error messages, e.g. "clientauth".
	ErrorPrefix string
	// Namespace is the credential store namespace.
	Namespace string
	// KeyringService is the OS keyring service name.
	KeyringService string
	// KeyringAccountPrefix prefixes the derived root-scoped keyring account.
	KeyringAccountPrefix string
	// KeyringAccountDomain separates root-scoped account derivations.
	KeyringAccountDomain string
	// MarkerFile, LockFile, and TempPrefix are root-relative file names.
	MarkerFile string
	LockFile   string
	TempPrefix string
	// PlainDir is the plaintext store directory; empty means "clientauth-plaintext".
	PlainDir string
	// Keyring overrides the OS keyring; nil uses zalando/go-keyring.
	Keyring Keyring
	// LegacyEvidence optionally reports pre-marker keyring enrollment in root.
	LegacyEvidence func(root *os.Root, dir string) (bool, error)
	// LegacyKeyringAccount optionally names a global pre-root-scoping keyring
	// account; empty disables legacy key lookup and migration.
	LegacyKeyringAccount string
}

func (c Config) plainDir() string {
	if c.PlainDir == "" {
		return defaultPlainDir
	}
	return c.PlainDir
}

// Validate rejects incomplete configs and unsafe or colliding file names.
func (c Config) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"ErrorPrefix", c.ErrorPrefix}, {"Namespace", c.Namespace}, {"KeyringService", c.KeyringService},
		{"KeyringAccountPrefix", c.KeyringAccountPrefix}, {"KeyringAccountDomain", c.KeyringAccountDomain},
		{"MarkerFile", c.MarkerFile}, {"LockFile", c.LockFile}, {"TempPrefix", c.TempPrefix},
	} {
		if f.value == "" {
			return fmt.Errorf("credentialbackend: config %s is required", f.name)
		}
	}
	names := []struct{ name, value string }{
		{"MarkerFile", c.MarkerFile}, {"LockFile", c.LockFile}, {"TempPrefix", c.TempPrefix}, {"PlainDir", c.plainDir()},
	}
	seen := map[string]string{}
	for _, f := range names {
		if !singleFileName(f.value) {
			return fmt.Errorf("credentialbackend: config %s must be a single file name", f.name)
		}
		if other, ok := seen[f.value]; ok {
			return fmt.Errorf("credentialbackend: config %s collides with %s", f.name, other)
		}
		seen[f.value] = f.name
	}
	return nil
}

// singleFileName reports a non-empty root-relative name with no separators.
func singleFileName(name string) bool {
	return name != "" && name != "." && !strings.Contains(name, "..") && !strings.ContainsAny(name, "/\\\x00")
}

// CleanAbs reports whether root is a non-empty, absolute, already-clean path.
func CleanAbs(root string) bool {
	return root != "" && filepath.IsAbs(root) && filepath.Clean(root) == root
}
