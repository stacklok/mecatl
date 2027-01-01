//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
)

// --- Package-internal caller surface ---

// ensureHostID returns the durable host ID, creating host.json from an
// ephemeral P-256 key when absent. The caller must hold .chatgpt-store.lock
// (see withStoreLock).
func ensureHostID(root *os.Root) (string, error) {
	id, err := readHostID(root)
	if !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	// Only the public half is used; the private key is dropped here.
	id, err = computeP256JWKThumbprint(&key.PublicKey)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(hostRecord{Version: 1, ExtAgentHostID: id})
	if err != nil {
		return "", err
	}
	if err := credentialbackend.WritePrivateFile(root, hostFile, stateTempPrefix, data); err != nil {
		return "", err
	}
	return id, nil
}

// --- File-private state and helpers ---

const (
	hostFile     = "host.json"
	hostIDPrefix = "urn:ietf:params:oauth:jwk-thumbprint:sha-256:"
)

type hostRecord struct {
	Version        int    `json:"version"`
	ExtAgentHostID string `json:"ext_agent_host_id"`
}

// computeP256JWKThumbprint returns the RFC 9278 URN of pub's RFC 7638 JWK
// thumbprint (SHA-256, base64url without padding).
func computeP256JWKThumbprint(pub *ecdsa.PublicKey) (string, error) {
	if pub == nil || pub.Curve != elliptic.P256() {
		return "", errors.New("chatgpt: host key must be P-256")
	}
	// SEC 1 uncompressed point: 0x04 || X || Y, each fixed-width and
	// left-zero-padded to 32 bytes as RFC 7518 §6.2.1.2 requires.
	point, err := pub.Bytes()
	if err != nil || len(point) != 65 {
		return "", errors.New("chatgpt: invalid host key")
	}
	enc := base64.RawURLEncoding
	// RFC 7638 §3.2: required members only, lexicographic order, no whitespace.
	canonical := `{"crv":"P-256","kty":"EC","x":"` + enc.EncodeToString(point[1:33]) + `","y":"` + enc.EncodeToString(point[33:]) + `"}`
	sum := sha256.Sum256([]byte(canonical))
	return hostIDPrefix + enc.EncodeToString(sum[:]), nil
}

// validateHostID reports whether id is an RFC 9278 SHA-256 JWK thumbprint URN.
func validateHostID(id string) bool {
	digest, ok := strings.CutPrefix(id, hostIDPrefix)
	if !ok || len(digest) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(digest)
	return err == nil && len(raw) == sha256.Size && base64.RawURLEncoding.EncodeToString(raw) == digest
}

// readHostID returns the validated host ID; a missing host.json matches
// os.ErrNotExist.
func readHostID(root *os.Root) (string, error) {
	var rec hostRecord
	if err := readPrivateJSON(root, hostFile, &rec); err != nil {
		return "", err
	}
	if rec.Version != 1 || !validateHostID(rec.ExtAgentHostID) {
		return "", stateErr()
	}
	return rec.ExtAgentHostID, nil
}
