package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
)

// chatGPTHome isolates HOME/XDG with no API keys and no auth.yaml. It plants a
// ChatGPT registration at the conventional root only when enroll is set.
func chatGPTHome(t *testing.T, enroll bool) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	settings, _ := followupHome(t, "{}\n", "")
	if enroll {
		chatgpttest.PlantRegistration(t, filepath.Join(filepath.Dir(settings), "chatgpt"))
	}
}

func TestChatGPTOnlyUserStartsEmbeddedMecatui(t *testing.T) {
	chatGPTHome(t, true)
	cfg, err := parseFlags([]string{"--workspace", "/abs"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.providerKeys.Any() {
		t.Fatal("a ChatGPT registration counted as an API-key credential")
	}
	if cfg.providerKeys.AuthFileWarning != "" {
		t.Fatalf("spurious missing auth.yaml warning for a ChatGPT-only user: %q", cfg.providerKeys.AuthFileWarning)
	}
	if err := validateEmbeddedProvider(cfg); err != nil {
		t.Fatalf("validateEmbeddedProvider: %v", err)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	embedded := embeddedConfig(cfg, port.NopDiagnostics{})
	if embedded.ChatGPTRoot == "" || !app.ChatGPTAvailable(embedded) {
		t.Fatalf("embeddedConfig ChatGPTRoot = %q (available=%v), want enrolled ChatGPT root", embedded.ChatGPTRoot, app.ChatGPTAvailable(embedded))
	}
}

func TestUnenrolledChatGPTDoesNotSatisfyEmbeddedProvider(t *testing.T) {
	chatGPTHome(t, false)
	cfg, err := parseFlags([]string{"--workspace", "/abs"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !strings.Contains(cfg.providerKeys.AuthFileWarning, "file not found and no provider credentials") {
		t.Fatalf("missing auth.yaml warning was suppressed without a registration: %q", cfg.providerKeys.AuthFileWarning)
	}
	if err := validateEmbeddedProvider(cfg); err == nil || !strings.Contains(err.Error(), "no LLM provider configured") {
		t.Fatalf("validateEmbeddedProvider = %v, want no-provider error", err)
	}
}

func TestProvidersSetDefaultResolvesChatGPT(t *testing.T) {
	chatGPTHome(t, true)
	provider, model, err := resolveProviderDefaultWithContext(context.Background(), "chatgpt", "gpt-5.4")
	if err != nil || provider != "chatgpt" || model != "gpt-5.4" {
		t.Fatalf("resolveProviderDefaultWithContext = %q, %q, %v", provider, model, err)
	}

	chatGPTHome(t, false)
	if _, _, err := resolveProviderDefaultWithContext(context.Background(), "chatgpt", "gpt-5.4"); err == nil {
		t.Fatal("chatgpt resolved as a deployment default without a registration")
	}
}
