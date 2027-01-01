//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package credentialstore

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// PlainFileStore is an owner-only plaintext local-file credential store.
type PlainFileStore struct{ *localFileStore }

// NewPlainFile constructs an owner-only plaintext store below the dedicated
// clientauth-plaintext directory. It shares the encrypted store's local CAS and
// filesystem-safety substrate but performs no encryption.
func NewPlainFile(root, namespace string) (*PlainFileStore, error) {
	return openPlainFile(root, plainDirectory, namespace, false)
}

// OpenExistingPlainFile opens an existing plaintext store without creating or
// changing the root or namespace.
func OpenExistingPlainFile(root, namespace string) (*PlainFileStore, error) {
	return openPlainFile(root, plainDirectory, namespace, true)
}

// NewPlainFileInDir constructs an owner-only plaintext store below root/dirName.
// dirName is one segment of at most 64 bytes: lowercase letters, digits, '.',
// '-', or '_', starting with a letter or digit and not prefixed "ns-v1-" (the
// encrypted namespace directories).
func NewPlainFileInDir(root, dirName, namespace string) (*PlainFileStore, error) {
	return openPlainFile(root, dirName, namespace, false)
}

// OpenExistingPlainFileInDir opens an existing plaintext store below
// root/dirName without creating or changing the root or directory.
func OpenExistingPlainFileInDir(root, dirName, namespace string) (*PlainFileStore, error) {
	return openPlainFile(root, dirName, namespace, true)
}

const (
	plainDirectory       = "clientauth-plaintext"
	maxPlainDirBytes     = 64
	plainHeaderBytes     = 16
	plainGenerationBytes = 16
	plainVersion         = byte(1)
	plainRecordDomain    = "mecatl/credentialstore/plain-record/v1"
)

func openPlainFile(root, dirName, namespace string, existing bool) (*PlainFileStore, error) {
	if err := validatePlainDirectory(dirName); err != nil {
		return nil, fmt.Errorf("open plaintext credential store: %w", err)
	}
	if err := validateNamespace(namespace); err != nil {
		return nil, fmt.Errorf("open plaintext credential store: %w", err)
	}
	if root == "" || !filepath.IsAbs(root) {
		return nil, fmt.Errorf("open plaintext credential store: %w", ErrUnavailable)
	}
	root = filepath.Clean(root)
	canonicalRoot, err := canonicalPrivateRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open plaintext credential store: %w", err)
	}
	root = canonicalRoot
	if existing {
		err = validateExistingPrivateRoot(root)
	} else {
		err = ensurePrivateRoot(root, syncDirectory)
	}
	if err != nil {
		return nil, fmt.Errorf("open plaintext credential store: %w", err)
	}
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return nil, unavailable("open credential root", err)
	}
	defer func() { _ = rootHandle.Close() }()
	if existing {
		err = validateExistingPrivateDir(rootHandle, dirName)
	} else {
		err = ensurePrivateDir(rootHandle, dirName, syncDirectory)
	}
	if err != nil {
		return nil, err
	}
	nsRoot, err := rootHandle.OpenRoot(dirName)
	if err != nil {
		return nil, unavailable("open plaintext credential namespace", err)
	}
	return &PlainFileStore{localFileStore: &localFileStore{
		plain: true, namespace: []byte(namespace), nsPath: filepath.Join(root, dirName), nsRoot: nsRoot, ops: defaultFileOps(),
	}}, nil
}

func validatePlainDirectory(dirName string) error {
	if len(dirName) == 0 || len(dirName) > maxPlainDirBytes || strings.HasPrefix(dirName, "ns-v1-") {
		return ErrUnavailable
	}
	for i := range len(dirName) {
		b := dirName[i]
		isAlnum := ('a' <= b && b <= 'z') || ('0' <= b && b <= '9')
		if i == 0 && !isAlnum {
			return ErrUnavailable
		}
		if !isAlnum && b != '.' && b != '-' && b != '_' {
			return ErrUnavailable
		}
	}
	return nil
}

var plainMagic = [8]byte{'M', 'E', 'C', 'A', 'T', 'L', 'P', 0}

func sealPlainRecord(namespace, recordKey, value []byte, random io.Reader) ([]byte, Version, error) {
	if random == nil {
		random = rand.Reader
	}
	if len(value) > MaxValueBytes {
		return nil, Version{}, ErrTooLarge
	}
	out := make([]byte, plainHeaderBytes+plainGenerationBytes+len(value))
	copy(out[:8], plainMagic[:])
	out[8] = plainVersion
	binary.BigEndian.PutUint32(out[12:16], uint32(len(value))) // #nosec G115 -- value is bounded to one MiB.
	if _, err := io.ReadFull(random, out[plainHeaderBytes:plainHeaderBytes+plainGenerationBytes]); err != nil {
		return nil, Version{}, unavailable("generate plaintext credential record", err)
	}
	copy(out[plainHeaderBytes+plainGenerationBytes:], value)
	return out, plainRecordVersion(namespace, recordKey, out), nil
}

func openPlainRecord(namespace, recordKey, record []byte) ([]byte, Version, error) {
	if len(record) < plainHeaderBytes+plainGenerationBytes || len(record) > plainHeaderBytes+plainGenerationBytes+MaxValueBytes ||
		!bytes.Equal(record[:8], plainMagic[:]) || record[8] != plainVersion || record[9] != 0 || record[10] != 0 || record[11] != 0 {
		return nil, Version{}, ErrCorrupt
	}
	valueLen := binary.BigEndian.Uint32(record[12:16])
	if uint64(len(record)) != uint64(plainHeaderBytes+plainGenerationBytes)+uint64(valueLen) {
		return nil, Version{}, ErrCorrupt
	}
	value := bytes.Clone(record[plainHeaderBytes+plainGenerationBytes:])
	return value, plainRecordVersion(namespace, recordKey, record), nil
}

func plainRecordVersion(namespace, recordKey, record []byte) Version {
	return Version{token: sha256.Sum256(frameFields(plainRecordDomain, namespace, recordKey, record)), valid: true}
}
