package apicheck

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/contracts/sessionaffinity"
	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
)

func TestSessionHeaderVectorCopiesMatchCanonical(t *testing.T) {
	repo := repoRoot(t)
	canonicalPath := filepath.Join(repo, "testdata", "session_header_values.json")
	canonical, err := os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatalf("read canonical session-header vectors: %v", err)
	}
	for _, path := range []string{
		filepath.Join(repo, "contracts", "sessionaffinity", "testdata", "session_header_values.json"),
		filepath.Join(repo, "provider", "anthropic", "testdata", "session_header_values.json"),
		filepath.Join(repo, "provider", "openai", "testdata", "session_header_values.json"),
		filepath.Join(repo, "provider", "openaichat", "testdata", "session_header_values.json"),
	} {
		got, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Errorf("read module-local vectors %s: %v", path, readErr)
			continue
		}
		if !bytes.Equal(got, canonical) {
			t.Errorf("module-local vectors %s differ from canonical %s", path, canonicalPath)
		}
	}
}

// TestProviderHTTPSessionHeaderParity guards the engine/adapter/kernel/providerhttp
// mirror against drift from contracts/sessionaffinity without coupling the
// contracts leaf module to engine or dragging gRPC into standalone provider modules.
func TestProviderHTTPSessionHeaderParity(t *testing.T) {
	if providerhttp.SessionHeaderName != sessionaffinity.HeaderName {
		t.Errorf("SessionHeaderName = %q, want %q", providerhttp.SessionHeaderName, sessionaffinity.HeaderName)
	}
	if providerhttp.RootSessionHeaderName != sessionaffinity.RootHeaderName {
		t.Errorf("RootSessionHeaderName = %q, want %q", providerhttp.RootSessionHeaderName, sessionaffinity.RootHeaderName)
	}
	if providerhttp.MaxSessionHeaderBytes != sessionaffinity.MaxValueBytes {
		t.Errorf("MaxSessionHeaderBytes = %d, want %d", providerhttp.MaxSessionHeaderBytes, sessionaffinity.MaxValueBytes)
	}

	canonicalPath := filepath.Join(repoRoot(t), "testdata", "session_header_values.json")
	data, err := os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatalf("read canonical session-header vectors: %v", err)
	}
	var vectors []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
		Legal bool   `json:"legal"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatalf("unmarshal canonical session-header vectors: %v", err)
	}
	for _, vector := range vectors {
		t.Run(vector.Name, func(t *testing.T) {
			want := sessionaffinity.ValidValue(vector.Value)
			if want != vector.Legal {
				t.Fatalf("contracts/sessionaffinity.ValidValue(%q) = %v, want %v", vector.Value, want, vector.Legal)
			}
			if got := providerhttp.ValidSessionHeaderValue(vector.Value); got != want {
				t.Fatalf("providerhttp.ValidSessionHeaderValue(%q) = %v, want %v", vector.Value, got, want)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		value string
		want  bool
	}{
		{"single", "a", true},
		{"tilde", "~", true},
		{"max_bytes", strings.Repeat("x", sessionaffinity.MaxValueBytes), true},
		{"too_long", strings.Repeat("x", sessionaffinity.MaxValueBytes+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionaffinity.ValidValue(tc.value); got != tc.want {
				t.Fatalf("contracts/sessionaffinity.ValidValue(%q) = %v, want %v", tc.value, got, tc.want)
			}
			if got := providerhttp.ValidSessionHeaderValue(tc.value); got != tc.want {
				t.Fatalf("providerhttp.ValidSessionHeaderValue(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}
