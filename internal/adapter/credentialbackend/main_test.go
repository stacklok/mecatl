package credentialbackend

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestMain(m *testing.M) {
	MaybeRunHelper(os.Args)
	os.Exit(m.Run())
}

// testConfig mirrors clientauth's identity; clientauth pins the real values.
func testConfig(k Keyring) Config {
	return Config{
		ErrorPrefix:          "clientauth",
		Namespace:            "mecatl/clientauth/oidc/v1",
		KeyringService:       "mecatl.mecatui.clientauth",
		KeyringAccountPrefix: "encrypted-store-key/v1",
		KeyringAccountDomain: "mecatl/clientauth/keyring-account/v1\x00",
		MarkerFile:           "clientauth-credential-backend.json",
		LockFile:             ".clientauth-store-key.lock",
		TempPrefix:           ".clientauth-backend-*",
		PlainDir:             "clientauth-plaintext",
		Keyring:              k,
		LegacyKeyringAccount: "encrypted-store-key/v1",
	}
}

// chatgptConfig is the second consumer's identity, without legacy state.
func chatgptConfig(k Keyring) Config {
	return Config{
		ErrorPrefix:          "chatgpt",
		Namespace:            "mecatl/chatgpt/siwc/v1",
		KeyringService:       "mecatl.chatgpt.siwc",
		KeyringAccountPrefix: "encrypted-store-key/v1",
		KeyringAccountDomain: "mecatl/chatgpt/keyring-account/v1\x00",
		MarkerFile:           "chatgpt-credential-backend.json",
		LockFile:             ".chatgpt-store-key.lock",
		TempPrefix:           ".chatgpt-backend-*",
		PlainDir:             "chatgpt-plaintext",
		Keyring:              k,
	}
}

type memoryKeyring struct {
	mu       sync.Mutex
	values   map[string]string
	setCount int
	getCount int
}

func newMemoryKeyring() *memoryKeyring { return &memoryKeyring{values: make(map[string]string)} }
func (m *memoryKeyring) Get(_, account string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCount++
	value, ok := m.values[account]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return value, nil
}
func (m *memoryKeyring) Set(_, account, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[account] = value
	m.setCount++
	return nil
}
func (m *memoryKeyring) put(account string, key []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[account] = base64.RawStdEncoding.EncodeToString(key)
}
func (m *memoryKeyring) value(account string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[account]
	return value, ok
}

// failingKeyring models a present but locked or refusing OS keyring.
type failingKeyring struct {
	mu    sync.Mutex
	calls int
}

func (k *failingKeyring) Get(string, string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls++
	return "", errors.New("fixture keyring locked")
}
func (k *failingKeyring) Set(string, string, string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls++
	return errors.New("fixture keyring locked")
}
func (k *failingKeyring) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.calls
}

type fakeKeys struct {
	key []byte
	err error
}

func (f fakeKeys) StoreKey(context.Context) ([]byte, error)         { return f.key, f.err }
func (f fakeKeys) ExistingStoreKey(context.Context) ([]byte, error) { return f.key, f.err }

func bytesOf(value byte) []byte { return bytes.Repeat([]byte{value}, 32) }
