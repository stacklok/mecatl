package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
)

func TestMecak8sRejectsChatGPTDefaultProvider(t *testing.T) {
	const want = "mecak8s: chatgpt OAuth is unsupported; use an API-key provider or mecated/mecatui"
	for _, args := range [][]string{
		{"--default-provider", "chatgpt"},
		{"--mock", "--default-provider=chatgpt"},
	} {
		if _, err := parseFlags(args); err == nil || err.Error() != want {
			t.Errorf("parseFlags(%v) error = %v, want %q", args, err, want)
		}
	}
}

// TestMecak8sIgnoresAmbientChatGPTRegistration plants a real registration under
// the ambient XDG config root (the poisoned-state negative control) and proves
// mecak8s neither projects the root nor registers chatgpt through Build.
func TestMecak8sIgnoresAmbientChatGPTRegistration(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "OPENCODE_API_KEY"} {
		t.Setenv(name, "")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", t.TempDir())
	root := filepath.Join(xdg, "mecatl", "chatgpt")
	chatgpttest.PlantRegistration(t, root)
	// Positive control: the planted state is recognized when explicitly injected.
	if !app.ChatGPTAvailable(app.Config{ChatGPTRoot: root}) {
		t.Fatal("planted registration is not available when injected")
	}

	// Build WITHOUT --mock so buildProviderRegistryContext exercises the real
	// non-mock provider registration path (including newChatGPTEntry).
	cfg, err := parseFlags([]string{"--posture", "strict", "--no-soul", "--no-user-model", "--permissions-conventional=false", "--agents-conventional=false"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	cfg.sessionLeaseK8sNamespace = ""
	ac := appConfig(cfg, port.NopDiagnostics{}, observability{})
	if ac.ChatGPTRoot != "" {
		t.Fatalf("app.Config.ChatGPTRoot = %q, want empty: mecak8s must ignore ambient ChatGPT state", ac.ChatGPTRoot)
	}
	if _, _, err := ac.ProviderCredentialLoader.Load(nil); err != nil {
		t.Fatalf("ProviderCredentialLoader.Load: %v", err)
	}
	built, err := buildIsolated(t, context.Background(), ac)
	if err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	defer built.Close()
	sawAnthropic := false
	for _, model := range built.Service.ListModels(context.Background()) {
		if model.GetProviderId() == "chatgpt" {
			t.Fatalf("chatgpt leaked into the built registry: %+v", model)
		}
		if model.GetProviderId() == "anthropic" {
			sawAnthropic = true
		}
	}
	if !sawAnthropic {
		t.Fatal("non-mock anthropic provider absent from built registry; test did not exercise real provider registration")
	}
	for _, status := range built.Service.ProviderStatuses() {
		if status.GetProviderId() == "chatgpt" {
			t.Fatalf("chatgpt leaked into provider_status: %+v", status)
		}
	}
}
