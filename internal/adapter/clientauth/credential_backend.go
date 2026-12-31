//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package clientauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

// CredentialStoreMode is the login-only backend selector.
type CredentialStoreMode = credentialbackend.Mode

// Supported login-only selectors.
const (
	CredentialStoreAuto    = credentialbackend.ModeAuto
	CredentialStoreKeyring = credentialbackend.ModeKeyring
	CredentialStoreFile    = credentialbackend.ModeFile
)

// CredentialBackend is the durable, closed backend vocabulary.
type CredentialBackend = credentialbackend.Backend

// Supported durable backends.
const (
	CredentialBackendKeyring = credentialbackend.BackendKeyring
	CredentialBackendFile    = credentialbackend.BackendFile
)

// CredentialStoreSelection reports the root's authoritative backend.
type CredentialStoreSelection = credentialbackend.Selection

var errBackendState = fmt.Errorf("clientauth: %w", credentialbackend.ErrBackendState)

// resolveConfig adds clientauth's pre-marker registry evidence to credentialConfig.
func resolveConfig() credentialbackend.Config {
	cfg := credentialConfig()
	cfg.LegacyEvidence = legacyBackendEvidence
	return cfg
}

// ResolveCredentialStore selects and pins a backend before interactive OAuth.
func ResolveCredentialStore(ctx context.Context, root string, requested CredentialStoreMode) (CredentialStoreSelection, error) {
	return credentialbackend.Resolve(ctx, root, requested, resolveConfig())
}

// OpenCredentialStore opens the selected creating store, never choosing a backend.
func OpenCredentialStore(ctx context.Context, root string, backend CredentialBackend) (credentialstore.Store, error) {
	return credentialbackend.Open(ctx, root, backend, resolveConfig())
}

// OpenExistingCredentialStore uses the existing pin, or pins valid legacy evidence.
func OpenExistingCredentialStore(ctx context.Context, root string) (credentialstore.Store, CredentialBackend, error) {
	return credentialbackend.OpenExisting(ctx, root, resolveConfig())
}

func legacyBackendEvidence(root *os.Root, path string) (bool, error) {
	data, err := credentialbackend.ReadPrivateFile(root, "clientauth-connections.json")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errBackendState
	}
	var raw registryRawFile
	if credentialbackend.DecodeStrictJSON(data, &raw) != nil || raw.Version != 1 || raw.Connections == nil {
		return false, errBackendState
	}
	registry := &Registry{path: filepath.Join(path, "clientauth-connections.json"), root: path, existingOnly: true}
	rows, err := registry.readRows()
	if err != nil {
		return false, errBackendState
	}
	for _, row := range rows {
		if !row.valid {
			return false, errBackendState
		}
		// Every alias must reach exactly this row; ambiguous evidence is not enrollment.
		found, err := registry.Find(row.connection.Identity.Target)
		if err != nil || !found.Identity.Equal(row.connection.Identity) {
			return false, errBackendState
		}
		if row.connection.ResourceURL != "" {
			found, err = registry.Find(row.connection.ResourceURL)
			if err != nil || !found.Identity.Equal(row.connection.Identity) {
				return false, errBackendState
			}
		}
	}
	return len(rows) > 0, nil
}
