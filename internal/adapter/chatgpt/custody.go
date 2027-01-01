//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

// EnrollmentState is the passive enrollment vocabulary.
type EnrollmentState string

// Supported enrollment states.
const (
	StateNotEnrolled       EnrollmentState = "not_enrolled"
	StateActive            EnrollmentState = "active"
	StateSignedOut         EnrollmentState = "signed_out"
	StatePlanUsageDisabled EnrollmentState = "plan_usage_disabled"
)

// Status is a secret-free projection of local enrollment state.
type Status struct {
	State    EnrollmentState
	ClientID string
	Email    string
	// Backend is the pinned custody backend, or empty when none is pinned.
	Backend   credentialbackend.Backend
	UpdatedAt time.Time
}

// HasRegistration reports whether root holds any saved registration, signed
// out or not. It reads only registrations.json and never opens the credential
// store, the OS keyring, or D-Bus. A missing root or file reports false.
func HasRegistration(root string) (bool, error) {
	handle, err := openPassiveRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = handle.Close() }()
	regs, err := readRegistrations(handle)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(regs.Registrations) > 0, nil
}

// InspectStatus reports enrollment from registrations.json and the backend
// marker's metadata. Like HasRegistration it is filesystem-only.
func InspectStatus(root string) (Status, error) {
	handle, err := openPassiveRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return Status{State: StateNotEnrolled}, nil
	}
	if err != nil {
		return Status{}, err
	}
	defer func() { _ = handle.Close() }()
	regs, err := readRegistrations(handle)
	if errors.Is(err, os.ErrNotExist) {
		return Status{State: StateNotEnrolled}, nil
	}
	if err != nil {
		return Status{}, err
	}
	backend, err := credentialbackend.ReadPin(handle, backendConfig(nil))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Status{}, err
	}
	reg, ok := regs.active()
	if !ok {
		return Status{State: StateNotEnrolled, Backend: backend}, nil
	}
	status := Status{State: StateActive, ClientID: reg.ClientID, Email: reg.Email, Backend: backend, UpdatedAt: reg.UpdatedAt}
	switch {
	case reg.SignedOut:
		status.State = StateSignedOut
	case !reg.PlanUsageEnabled:
		status.State = StatePlanUsageDisabled
	}
	return status, nil
}

// TokenBundle is one client's OAuth token set. Every field is unexported and
// all fmt and slog renderings are redacted.
type TokenBundle struct {
	accessToken       string
	refreshToken      string
	idToken           string
	tokenType         string
	expiresAt         time.Time
	earliestRefreshAt time.Time
	scopes            []string
	savedAt           time.Time
}

var (
	_ fmt.Formatter  = TokenBundle{}
	_ slog.LogValuer = TokenBundle{}
)

// ExpiresAt returns the access token expiry.
func (b TokenBundle) ExpiresAt() time.Time { return b.expiresAt }

// EarliestRefreshAt returns the server-advised earliest refresh time, if any.
func (b TokenBundle) EarliestRefreshAt() time.Time { return b.earliestRefreshAt }

// Scopes returns a copy of the granted scopes.
func (b TokenBundle) Scopes() []string { return slices.Clone(b.scopes) }

// SavedAt returns when the bundle was last persisted.
func (b TokenBundle) SavedAt() time.Time { return b.savedAt }

// HasAccessToken reports whether an access token is present.
func (b TokenBundle) HasAccessToken() bool { return b.accessToken != "" }

// HasRefreshToken reports whether a refresh token is present.
func (b TokenBundle) HasRefreshToken() bool { return b.refreshToken != "" }

// HasIDToken reports whether an id_token is present.
func (b TokenBundle) HasIDToken() bool { return b.idToken != "" }

// Format renders presence flags and expiry only, for every verb and flag.
func (b TokenBundle) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "chatgpt.TokenBundle{[REDACTED] access:"+strconv.FormatBool(b.HasAccessToken())+
		" refresh:"+strconv.FormatBool(b.HasRefreshToken())+" identity:"+strconv.FormatBool(b.HasIDToken())+
		" expires_at:"+b.expiresAt.UTC().Format(time.RFC3339)+"}")
}

// LogValue gives slog the same redacted projection as Format.
func (b TokenBundle) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tokens", "[REDACTED]"),
		slog.Bool("access", b.HasAccessToken()),
		slog.Bool("refresh", b.HasRefreshToken()),
		slog.Bool("identity", b.HasIDToken()),
		slog.Time("expires_at", b.expiresAt.UTC()),
	)
}

// --- Package-internal caller surface ---

const (
	storeLockFile     = ".chatgpt-store.lock"
	registrationsFile = "registrations.json"
	stateTempPrefix   = ".chatgpt-state-"

	maxSubjectBytes = 255
	maxEmailBytes   = 320
)

// backendConfig is this package's byte-exact credentialbackend identity. It
// has no legacy keyring state to discover or migrate.
func backendConfig(kr credentialbackend.Keyring) credentialbackend.Config {
	return credentialbackend.Config{
		ErrorPrefix:          "chatgpt",
		Namespace:            "mecatl/chatgpt/siwc/v1",
		KeyringService:       "mecatl.chatgpt.siwc",
		KeyringAccountPrefix: "encrypted-store-key/v1",
		KeyringAccountDomain: "mecatl/chatgpt/keyring-account/v1\x00",
		MarkerFile:           "chatgpt-credential-backend.json",
		LockFile:             ".chatgpt-store-key.lock",
		TempPrefix:           ".chatgpt-backend-*",
		PlainDir:             "chatgpt-plaintext",
		Keyring:              kr,
	}
}

// withStoreLock runs fn while holding <root>/.chatgpt-store.lock, the
// outermost lock (order: see the package comment). Separate flock descriptors
// serialize goroutines and processes alike; waiting stops when ctx ends. The
// lock must never be held across an interactive browser wait.
func withStoreLock(ctx context.Context, root string, create bool, fn func(canonicalRoot string, rootHandle *os.Root) error) error {
	return credentialbackend.WithRootLock(ctx, root, create, storeLockFile, fn)
}

// readPrivateJSON strictly decodes a private file in root. A missing file
// matches os.ErrNotExist; anything else unsafe or malformed is ErrStateInvalid.
func readPrivateJSON(root *os.Root, name string, out any) error {
	data, err := credentialbackend.ReadPrivateFile(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err != nil || credentialbackend.DecodeStrictJSON(data, out) != nil {
		return stateErr()
	}
	return nil
}

// validNewClientID additionally rejects the dynamic-registration placeholder,
// which never identifies a registered client.
func validNewClientID(s string) bool {
	return validClientID(s) && s != DynamicRegistrationClientID
}

func validSubject(s string) bool {
	return len(s) <= maxSubjectBytes && validClientID(s)
}

// validEmail accepts an optional display email: valid UTF-8, trimmed, bounded,
// and free of control characters.
func validEmail(s string) bool {
	if len(s) > maxEmailBytes || !utf8.ValidString(s) || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// registration is non-secret metadata for one registered client.
type registration struct {
	ClientID         string    `json:"client_id"`
	Issuer           string    `json:"issuer"`
	Subject          string    `json:"subject"`
	Email            string    `json:"email"`
	PlanUsageEnabled bool      `json:"plan_usage_enabled"`
	SignedOut        bool      `json:"signed_out"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// registrations is the registrations.json document.
type registrations struct {
	Version        int                     `json:"version"`
	ActiveClientID string                  `json:"active_client_id"`
	Registrations  map[string]registration `json:"registrations"`
}

func (r registrations) validate() error {
	if r.Version != 1 || r.Registrations == nil {
		return stateErr()
	}
	for key, reg := range r.Registrations {
		if key != reg.ClientID || !validNewClientID(key) || reg.Issuer != Issuer ||
			!validSubject(reg.Subject) || !validEmail(reg.Email) || reg.UpdatedAt.IsZero() {
			return stateErr()
		}
	}
	if r.ActiveClientID != "" {
		if _, ok := r.Registrations[r.ActiveClientID]; !ok {
			return stateErr()
		}
	}
	return nil
}

// active returns the active registration, if any.
func (r registrations) active() (registration, bool) {
	if r.ActiveClientID == "" {
		return registration{}, false
	}
	reg, ok := r.Registrations[r.ActiveClientID]
	return reg, ok
}

// readRegistrations reads and validates registrations.json. A missing file
// matches os.ErrNotExist.
func readRegistrations(root *os.Root) (registrations, error) {
	var regs registrations
	if err := readPrivateJSON(root, registrationsFile, &regs); err != nil {
		return registrations{}, err
	}
	if err := regs.validate(); err != nil {
		return registrations{}, err
	}
	return regs, nil
}

// writeRegistrations validates and atomically replaces registrations.json.
// The caller must hold .chatgpt-store.lock.
func writeRegistrations(root *os.Root, regs registrations) error {
	if err := regs.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(regs)
	if err != nil {
		return stateErr()
	}
	return credentialbackend.WritePrivateFile(root, registrationsFile, stateTempPrefix, data)
}

// encodeTokenBundle serializes a complete bundle for credentialstore.
func encodeTokenBundle(b TokenBundle) ([]byte, error) {
	s := storedTokenBundle{
		Version: 1, AccessToken: b.accessToken, RefreshToken: b.refreshToken, IDToken: b.idToken,
		TokenType: b.tokenType, ExpiresAt: b.expiresAt.UTC(), EarliestRefreshAt: b.earliestRefreshAt.UTC(),
		Scopes: slices.Clone(b.scopes), SavedAt: b.savedAt.UTC(),
	}
	if !s.valid() {
		return nil, stateErr()
	}
	// #nosec G117 -- serializing the secret record for credentialstore custody is the purpose.
	return json.Marshal(s)
}

// decodeTokenBundle strictly decodes a credentialstore record value.
func decodeTokenBundle(data []byte) (TokenBundle, error) {
	var s storedTokenBundle
	if credentialbackend.DecodeStrictJSON(data, &s) != nil || !s.valid() {
		return TokenBundle{}, stateErr()
	}
	return TokenBundle{
		accessToken: s.AccessToken, refreshToken: s.RefreshToken, idToken: s.IDToken, tokenType: s.TokenType,
		expiresAt: s.ExpiresAt, earliestRefreshAt: s.EarliestRefreshAt, scopes: s.Scopes, savedAt: s.SavedAt,
	}, nil
}

// --- File-private state and helpers ---

// validClientID reports an RFC 6749 client_id (*VSCHAR) usable as a
// credentialstore record key, without surrounding space.
func validClientID(s string) bool {
	if s == "" || len(s) > credentialstore.MaxRecordKeyBytes || strings.TrimSpace(s) != s {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7E {
			return false
		}
	}
	return true
}

// openPassiveRoot opens an existing root for read-only inspection. It never
// creates files, takes locks, or touches the OS keyring or D-Bus.
func openPassiveRoot(root string) (*os.Root, error) {
	_, handle, err := credentialbackend.OpenPrivateRoot(root, false)
	return handle, err
}

// storedTokenBundle is the credentialstore record value, keyed by
// []byte(clientID).
type storedTokenBundle struct {
	Version           int       `json:"version"`
	AccessToken       string    `json:"access_token"`
	RefreshToken      string    `json:"refresh_token"`
	IDToken           string    `json:"id_token"`
	TokenType         string    `json:"token_type"`
	ExpiresAt         time.Time `json:"expires_at"`
	EarliestRefreshAt time.Time `json:"earliest_refresh_at,omitzero"`
	Scopes            []string  `json:"scopes,omitempty"`
	SavedAt           time.Time `json:"saved_at"`
}

func (s storedTokenBundle) valid() bool {
	if s.Version != 1 || s.AccessToken == "" || s.RefreshToken == "" || s.IDToken == "" ||
		!strings.EqualFold(s.TokenType, "Bearer") || s.ExpiresAt.IsZero() || s.SavedAt.IsZero() {
		return false
	}
	for _, scope := range s.Scopes {
		if scope == "" || strings.ContainsFunc(scope, func(r rune) bool { return r <= ' ' || r >= 0x7F }) {
			return false
		}
	}
	return true
}
