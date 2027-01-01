//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
)

// --- Package-internal caller surface ---

// ensureHostID returns the durable host ID, creating host.json with a random
// RFC 9278-formatted URN when absent. The caller must hold .chatgpt-store.lock
// (see withStoreLock).
func ensureHostID(root *os.Root) (string, error) {
	id, err := readHostID(root)
	if !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	id = generateHostID()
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
	hostIDBytes  = 32
)

type hostRecord struct {
	Version        int    `json:"version"`
	ExtAgentHostID string `json:"ext_agent_host_id"`
}

// generateHostID returns 32 random bytes formatted as an RFC 9278 SHA-256 JWK
// thumbprint URN (base64url without padding).
func generateHostID() string {
	var raw [hostIDBytes]byte
	// crypto/rand.Read never returns an error (it aborts the program instead).
	_, _ = rand.Read(raw[:])
	return hostIDPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
}

// validateHostID reports whether id has the RFC 9278 SHA-256 JWK thumbprint URN shape.
func validateHostID(id string) bool {
	digest, ok := strings.CutPrefix(id, hostIDPrefix)
	if !ok || len(digest) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(digest)
	return err == nil && len(raw) == hostIDBytes && base64.RawURLEncoding.EncodeToString(raw) == digest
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
