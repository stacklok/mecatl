//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package credentialstore

import (
	"context"
	"fmt"
)

// EncryptedFileStore is unavailable on platforms without the reviewed POSIX
// ownership, flock, atomic-rename, and directory-sync semantics.
type EncryptedFileStore struct{}

// NewEncryptedFile fails without filesystem side effects on unsupported
// platforms. No weaker fallback is selected implicitly.
func NewEncryptedFile(_, _ string, _ []byte) (*EncryptedFileStore, error) {
	return nil, fmt.Errorf("open encrypted credential store: unsupported platform: %w", ErrUnavailable)
}

// ReplaceCorrupt is unavailable on platforms without the encrypted-file store.
func (*EncryptedFileStore) ReplaceCorrupt(context.Context, []byte, []byte) (Record, error) {
	return Record{}, ErrUnavailable
}

// OpenExistingEncryptedFile is unavailable on unsupported platforms.
func OpenExistingEncryptedFile(_, _ string, _ []byte) (*EncryptedFileStore, error) {
	return nil, ErrUnavailable
}

// Get is unavailable on unsupported platforms.
func (*EncryptedFileStore) Get(context.Context, []byte) (Record, error) {
	return Record{}, ErrUnavailable
}

// Put is unavailable on unsupported platforms.
func (*EncryptedFileStore) Put(context.Context, []byte, []byte, *Version) (Record, error) {
	return Record{}, ErrUnavailable
}

// Delete is unavailable on unsupported platforms.
func (*EncryptedFileStore) Delete(context.Context, []byte, Version) error { return ErrUnavailable }

// DeleteCorrupt is unavailable on unsupported platforms.
func (*EncryptedFileStore) DeleteCorrupt(context.Context, []byte) error { return ErrUnavailable }

// Close has no resource to release on unsupported platforms.
func (*EncryptedFileStore) Close() error { return nil }

// Capabilities reports no persistence or CAS on unsupported platforms.
func (*EncryptedFileStore) Capabilities() Capabilities { return Capabilities{} }
