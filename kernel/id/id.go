//go:generate go -C .. run ./internal/dtogen/cmd/dtogen -dir id -emit cbor,clone,equal -out zz_cbor_generated.go

// Package id provides typed, fixed-length Mecatl resource identifiers.
// IDs contain a three-uppercase-ASCII-letter kind prefix and 22 independent, uniformly random
// characters from the Bitcoin base58 alphabet. They are case-sensitive and have
// no timestamp or checksum. Commit content addresses are a separate contract.
package id

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
)

// Kind is a three-uppercase-ASCII-letter resource prefix. Identity packages own
// their prefixes and enforce their exact kind when parsing typed IDs. This
// package validates syntax only; it neither registers kinds nor reserves names.
type Kind string

// ID is a validated resource identifier. Its zero value is unset, not valid.
// IDs are comparable and may be used as map keys. CBOR is the validated ID text.
//
//dtogen:validate validateCBOR
//dtogen:include
type ID struct {
	value string `cbor:",value" cborlimit:"bytes=25"` //nolint:revive // dtogen's explicit transparent representation, not a standard CBOR tag option.
}

// New generates an ID of the given kind using secure, unbiased randomness.
// It panics for a malformed kind or if secure randomness is unavailable.
// The caller must enforce uniqueness with create-only storage operations;
// generation alone does not reserve an identity.
func New(kind Kind) ID {
	v, err := newID(kind, rand.Reader)
	if err != nil {
		panic(err)
	}
	return v
}

// Parse validates a full ID without trimming, case folding, or abbreviation.
func Parse(s string) (ID, error) {
	if err := checkSyntax(s); err != nil {
		return ID{}, err
	}
	return ID{value: s}, nil
}

// Valid reports whether v holds a syntactically valid ID, without allocating.
// It is false for the zero ID. Typed identity packages additionally check kind.
func (v ID) Valid() bool { return checkSyntax(v.value) == nil }

// Kind returns the resource kind, or the empty kind for an unset ID.
func (v ID) Kind() Kind {
	if v.value == "" {
		return ""
	}
	return Kind(v.value[:kindLen])
}

// String returns the full ID, or an empty string for an unset ID.
func (v ID) String() string { return v.value }

// --- Package-internal caller surface ---

// validateCBOR uses the shared syntax check as the authority for persisted ID validity.
func (v ID) validateCBOR() error { return checkSyntax(v.value) }

// --- File-private state and helpers ---

const (
	alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	bodyLen  = 22
	kindLen  = 3
)

var (
	errLength    = errors.New("invalid ID length")
	errKind      = errors.New("invalid ID kind")
	errCharacter = errors.New("invalid ID character")
)

// newID keeps the entropy source private and injectable for deterministic tests.
// rand.Int performs unbiased rejection sampling; failures discard the partial ID.
func newID(kind Kind, source io.Reader) (ID, error) {
	if !validKind(kind) {
		return ID{}, errors.New("invalid ID kind")
	}
	var body [bodyLen]byte
	limit := big.NewInt(int64(len(alphabet)))
	for i := range body {
		n, err := rand.Int(source, limit)
		if err != nil {
			return ID{}, fmt.Errorf("generate ID: %w", err)
		}
		body[i] = alphabet[n.Int64()]
	}
	return ID{value: string(kind) + string(body[:])}, nil
}

// checkSyntax is the single syntax authority for Parse, Valid, and CBOR validation.
func checkSyntax(s string) error {
	if len(s) != kindLen+bodyLen {
		return errLength
	}
	if !validKind(Kind(s[:kindLen])) {
		return errKind
	}
	for i := kindLen; i < len(s); i++ {
		if !strings.ContainsRune(alphabet, rune(s[i])) {
			return errCharacter
		}
	}
	return nil
}

// validKind enforces prefix syntax independently of any domain's vocabulary.
func validKind(kind Kind) bool {
	if len(kind) != kindLen {
		return false
	}
	for i := range len(kind) {
		if kind[i] < 'A' || kind[i] > 'Z' {
			return false
		}
	}
	return true
}
